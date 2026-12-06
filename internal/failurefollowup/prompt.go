package failurefollowup

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Molten-Bot/agent_00/internal/agentruntime"
	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
)

const RequiredPrompt = "Review the failing log paths first, identify every root cause behind the failed task, fix the underlying agent_00 application issues in this repository, validate locally where possible, and summarize the verified results. The failed run's original task prompt is withheld and is not supplied here; do not reconstruct it, ask for it, or implement the product change it requested unless that change is required to fix agent_00 failure handling."

// RedactedTaskPromptNotice stands in for the failed run's task prompt inside
// follow-up context blocks. Follow-up runs execute against the agent_00
// repository, so prompt text that can name a customer's repositories, people,
// or source code must never be copied into them. The failing logs the notice
// points at can still carry those details, so it also bars copying them into
// anything this run leaves behind.
const RedactedTaskPromptNotice = "Task prompt: redacted by the harness. Follow-up runs execute against the agent_00 repository, so the failed run's prompt text is withheld because it can contain private repository, personnel, or source details. Diagnose from the failure context and the failing log paths above. Those logs can contain the same private details: use them only for diagnosis, and never copy customer repository names, URLs, branch names, file paths, personnel, or source snippets from them into agent_00 code, tests, docs, commit messages, pull request titles or bodies, or comments."

const FollowUpRepositoryURL = config.DefaultRepositoryURL

const FailureResponseInstruction = "When the current run ends with an unresolved failure, start the final response with explicit `Failure:` and `Error details:` fields on consecutive lines, in that order. Describe earlier failures fixed during the run under `Resolved issue:` after any blocker fields."
const humanActionFailureInstruction = "If human action is the only remaining blocker, use `Failure: Human action remains pending.` followed by `Error details:` naming the required action. Use the regular failure summary when repository changes or failed checks still need attention."
const rolloutFailureEvidenceInstruction = "If external provisioning blocks a production rollout, use `Failure: Production rollout remains pending.` as the summary. On the next line, name the verified prerequisites in the first sentence of `Error details:` and explicitly state that they require external provisioning. For example:\n\nFailure: Production rollout remains pending.\nError details: IAM setup and Secrets Manager configuration require external provisioning.\n\nInclude any pending repository work or failed checks in the same error details. Omit credential values."
const RuntimeToolingInstruction = "Runtime tooling available to agents includes Playwright for local browser testing, screenshots, and comparisons; npm for JavaScript package installs, scripts, tests, and builds; Python with pip and virtualenv; and Go tooling such as `go test` and `go build`. Use the matching local tooling when it fits the repository."
const ValidationToolingInstruction = "If local test or validation tooling is unavailable in this runtime (for example `command not found`, missing `node_modules`, a missing repository validation script or task, or restricted network access blocking dependency downloads), do not fail solely for that and do not use `Failure:` solely for that validation gap. Continue with repository changes, run any alternative checks you can, and clearly report the validation gap."
const ActivityPrivacyInstruction = "Before sharing repository or pull-request links in public activity, use `gh repo view OWNER/REPO --json isPrivate,nameWithOwner` during clone or PR tooling. Share repo and PR links only when GitHub reports `isPrivate:false`; never share private repository links."
const UninitializedRepoInstruction = "If a repository is not initialized after clone, use only gh CLI/git tools to create and push a main branch, then continue once git state is ready for work."
const RemoteOperationsInstruction = "Do not commit, push, create or update pull requests, or watch remote CI/CD from inside this agent runtime. Repository instructions may define when those lifecycle steps are allowed or what they must contain, but the harness performs them after your local work completes. Finish the repository changes and local validation you can perform, then leave the worktree changes for the harness."
const ActionableChangeInstruction = "For implementation or repository-change requests, do not stop at analysis. Produce the smallest correct repository diff that satisfies the request unless you can cite concrete file evidence that the requested outcome already exists."
const NoOpInstruction = "Only return a no-op when the task is genuinely review/investigation-only or you can cite concrete repository evidence that no file changes are required. Do not force an empty PR."

var ExecutionContract = strings.Join([]string{
	FailureResponseInstruction,
	humanActionFailureInstruction,
	rolloutFailureEvidenceInstruction,
	RuntimeToolingInstruction,
	ValidationToolingInstruction,
	ActivityPrivacyInstruction,
	UninitializedRepoInstruction,
	RemoteOperationsInstruction,
	ActionableChangeInstruction,
	NoOpInstruction,
}, "\n\n")

var FollowUpContract = strings.Join([]string{
	ExecutionContract,
	fmt.Sprintf(`Harness-managed follow-up targeting:
{"repos":["%s"],"targetSubdir":".","prompt":"%s"}`, FollowUpRepositoryURL, RequiredPrompt),
}, "\n\n")

const (
	LogFileName           = "terminal.log"
	LegacyTaskLogFileName = "term"
	FallbackLogSubdir     = "main"
	TruncatedErrorDetails = " | [error details truncated]"
)

func HasTruncatedErrorDetails(failure string) bool {
	report, _, _ := strings.Cut(failure, "\npersist task logs: ")
	return strings.HasSuffix(report, TruncatedErrorDetails)
}

var nonRemediableRepoAccessMarkers = []string{
	"write access to repository not granted",
	"requested url returned error: 403",
	".git denied to",
	"authentication failed",
	"could not read username for 'https://github.com'",
	"doesn't have the rights to pull the code",
	"doesn't have the rights to push a pr",
	"refusing to allow an oauth app to create or update workflow",
	"without workflow scope",
	"without `workflow` scope",
}

const githubSSHPermissionDeniedReason = "permission to repository denied"

const unreachableCoverageTargetReason = "coverage target cannot be met safely"
const missingSecurityContractReason = "security verification contract is missing"
const missingRemoteBranchReason = "remote branch does not exist"

// GitHubPushProtectionReason is the safe summary of a rejected Git push.
const GitHubPushProtectionReason = "GitHub push protection blocked publication"

// ErrGitHubPushProtection identifies a rejection observed during git push.
// Agent-authored text cannot establish that publication was rejected.
var ErrGitHubPushProtection = errors.New(GitHubPushProtectionReason)

// UnmergedDependencyReason identifies an agent-reported prerequisite PR.
const UnmergedDependencyReason = "required pull request is unmerged"

// ExternalRolloutPrerequisitesReason identifies external prerequisites that
// must be met before a rollout can continue.
const ExternalRolloutPrerequisitesReason = "rollout requires external prerequisites"

// ExternalEvidencePrerequisitesReason identifies evidence and access the runtime
// needs from an authorized source before the task can proceed.
const ExternalEvidencePrerequisitesReason = "task requires approved evidence and authorized access"

const LiveVerificationEnvironmentReason = "live query verification requires an authorized development bucket or query workgroup"

// OpenDependencyReason identifies an agent-reported open prerequisite.
const OpenDependencyReason = "required dependency is still open"

// HumanActionRequiredReason identifies work that must be completed by a person.
const HumanActionRequiredReason = "required human action is pending"

var agentFailureReportPrefix = regexp.MustCompile(`^(?:(?:codex: )?codex|(?:claude: )?claude) reported failure:`)
var agentSubprocessFailurePrefix = regexp.MustCompile(`^(?:codex|claude): (?:run|command)\b`)
var blockedReviewReportPrefix = regexp.MustCompile(`^(?:review: )?post-task review pass [0-9]+ was blocked:`)
var pendingHandoffSummary = regexp.MustCompile(`^failure: (?:[^.!?"\x60]+ )?(?:call|meeting) and email follow-up remain pending\.?$`)
var humanOutreachPrerequisite = regexp.MustCompile(`^(?:[^.!?"\x60|]+ )?(?:call|meeting) (?:needs|requires) (?:[^.!?"\x60|]+ and )?human outreach(?:[.\n]| \| |$)`)
var reportedValidationFailure = regexp.MustCompile(`\b(?:tests?|checks?|validation) (?:still )?(?:fail(?:s|ed|ing)?|did not pass)\b`)
var validationNeedsRepair = regexp.MustCompile(`\b(?:tests?|checks?|validation) (?:still )?(?:needs?|requires?) (?:fix(?:es|ing)|repairs?)\b`)

// HasReportedValidationFailure reports whether an agent describes a check that
// failed or needs repair.
func HasReportedValidationFailure(text string) bool {
	text = strings.ToLower(text)
	return reportedValidationFailure.MatchString(text) || validationNeedsRepair.MatchString(text)
}

// Match a blocker in the agent's failure summary. Error details can quote the
// same wording while describing a different, actionable failure. An apostrophe
// between word characters can be part of a contraction rather than a quote.
var unmergedDependencySummary = regexp.MustCompile(`^(?:codex: codex|claude: claude) reported failure: failure:(?:[^"'\x60\r\n]|\b'\b)*\bblocked by (?:an? |the )?unmerged (?:pull request |pr )?\x60?#[1-9][0-9]*\b`)

const rolloutEnvironment = `(?:dev|development|production)`
const rolloutOperationStatus = rolloutEnvironment + ` (?:rollout|deployment)`
const pendingRolloutStatus = ` (?:remains?|is|are)(?: still)? (?:pending|incomplete)`

var pendingLiveQueryVerification = regexp.MustCompile(`^failure:\s*(?:the )?live query verification` + pendingRolloutStatus + `\.?$`)
var missingLiveQueryEnvironment = regexp.MustCompile(`^(?:the |this )?(?:assigned |current )?runtime (?:has no|lacks(?: an?)?) authorized (?:dev|development) (?:bucket(?: or (?:query )?workgroup)?|(?:query )?workgroup)$`)

var pendingRolloutSummary = regexp.MustCompile(`^failure:\s*(?:(?:the )?` + rolloutOperationStatus + `(?: for #[1-9][0-9]*)?|#[1-9][0-9]* ` + rolloutOperationStatus + `)(?: and (?:container )?image verification)?` + pendingRolloutStatus + `\.?$`)
var outstandingProvisioning = regexp.MustCompile(` (?:remains?|are|is)(?: still)? (?:outstanding|pending)$`)
var externalProvisioningRequired = regexp.MustCompile(` (?:still )?requires? external provisioning$`)
var provisioningListSeparator = regexp.MustCompile(`, (?:and )?| and `)
var legacyRolloutPrerequisites = regexp.MustCompile(`^infrastructure changes, shared secrets manager key, and live verification (?:remains?|are)(?: still)? (?:outstanding|pending)$`)

const iamPrerequisite = `(?:production )?(?:scoped )?iam`
const secretPrerequisite = `(?:production )?(?:shared )?secrets manager`

var iamProvisioning = regexp.MustCompile(`^` + iamPrerequisite + ` (?:access|approval|provisioning)$`)
var secretProvisioning = regexp.MustCompile(`^` + secretPrerequisite + ` (?:(?:key|secret) )?provisioning$`)
var iamConfiguration = regexp.MustCompile(`^` + iamPrerequisite + `(?: (?:configuration|permissions?|polic(?:y|ies)|roles?|setup))?$`)
var secretConfiguration = regexp.MustCompile(`^(?:` + secretPrerequisite + ` (?:configuration|keys?|secrets?|setup)|(?:production )?shared reference keys?)$`)
var infrastructureResource = regexp.MustCompile(`^(?:production )?(?:infrastructure changes|(?:cloud |service )?accounts?|cloud resources?|(?:kubernetes |eks |ecs |gke |aks )?clusters?|credentials?|(?:tls |ssl )?certificates?|(?:database|network) (?:access|credentials)|databases?|dns(?: (?:delegation|records?|zones?))?|firewall rules?|kms keys?|(?:private )?networks?|subnets?|vpcs?|vpc endpoints?)$`)
var managedServicePrerequisite = regexp.MustCompile(`^(?:production )?(?:ecs|cloudwatch|(?:authorized )?vault access)$`)

const registryAccessPrerequisite = `(?:container )?registry (?:access|authorization|credentials)`
const containerTooling = `(?:container tooling|a container runtime|docker)`
const assignedRuntime = `(?:the |this )?(?:assigned |current )?runtime`
const containerToolingUnavailable = `(?:container tooling|(?:the )?container runtime|docker) (?:is |was )?unavailable(?: in ` + assignedRuntime + `)?`

var providerOnboarding = regexp.MustCompile(`^(?:external |cloud )?provider onboarding$`)
var registryAccess = regexp.MustCompile(`^` + registryAccessPrerequisite + `$`)
var deploymentPermissions = regexp.MustCompile(`^(?:` + rolloutEnvironment + ` )?deployment permissions?$`)
var runtimeRegistryAccessMissing = regexp.MustCompile(`^(?:` + assignedRuntime + ` (?:lacks?|has no|does not have) ` + registryAccessPrerequisite +
	`(?: (?:and|or) ` + containerTooling + `)?|(?:the )?` + registryAccessPrerequisite +
	`(?: and ` + containerTooling + `)? (?:is|are) (?:missing|unavailable) in ` + assignedRuntime +
	`)(?:,? and ` + containerToolingUnavailable + `)?$`)
var pendingRolloutVerification = regexp.MustCompile(`^(?:(?:the )?` + rolloutOperationStatus + ` and )?(?:container )?image verification` + pendingRolloutStatus + `$`)
var disabledRolloutStatus = regexp.MustCompile(`^(?:feature disabled|[a-z0-9][a-z0-9_-]*(?: and [a-z0-9][a-z0-9_-]*)* (?:flags?|evidence switches?) defaults?(?: to)? (?:off|disabled))$`)
var unavailableContainerValidation = regexp.MustCompile(`^(?:docker-backed (?:[a-z0-9_-]+ )*integration(?: tests?)? could not run because no container runtime was available|` + containerToolingUnavailable + `)$`)
var unverifiedProductionChecks = regexp.MustCompile(`^production (?:(?:api|database|data|endpoint|provider|service|statement|task|worker) ){0,3}(?:connectivity|reachability)(?:, root cause)?(?:,? and authenticated (?:[a-z0-9-]+ ){0,2}(?:reads?|retrieval))? (?:remains?|is|are) unverified$`)
var rolloutProgress = regexp.MustCompile(`^(?:added|implemented|updated|wired) \S`)
var rolloutProgressFollowOn = regexp.MustCompile(`^(?:added|implemented|updated|wired|tests cover) \S`)

const rolloutSentenceBreak = `[.!?…]+[ \t\p{Zs}]+|[.!?…]*\r`

var rolloutSentenceBoundary = regexp.MustCompile(rolloutSentenceBreak)
var unspacedRolloutStatusBoundary = regexp.MustCompile(`([.!?…]+)((?:[a-z0-9][a-z0-9_-]*(?: and [a-z0-9][a-z0-9_-]*)* (?:flags?|evidence switches?) defaults?(?: to)? (?:off|disabled)|feature disabled))`)

// Status statements can use unspaced ellipses. Progress and validation lines
// can contain commands such as `go test ./...`, so use spaced breaks there.
var rolloutStatementBoundary = regexp.MustCompile(rolloutSentenceBreak + `|\.{3,}|…+`)
var localRolloutValidationPassed = regexp.MustCompile(`^(?:all )?(?:local |repository |local repository )(?:tests|checks|validation) (?:(?:all )?passed|are passing)[.!]?$`)
var rolloutValidationPassed = regexp.MustCompile(`^validation passed for [^;\s][^;]*$`)
var rolloutSectionCheckPassed = regexp.MustCompile(`^[^;\s][^;]*[ :]passed[.!]?$`)
var rolloutSectionCheckBlocker = regexp.MustCompile(`^no\b|\b(?:0|zero) passed\b|\b(?:never|crash(?:ed|es|ing)?|couldn't|didn't)\b`)

const timeoutOutcome = `timed out|deadline exceeded`
const rolloutHTTPStatus = `http(?:/\d(?:\.\d)?)? `
const unauthenticatedRolloutProbe = `unauthenticated (?:mcp )?initialization returned ` + rolloutHTTPStatus + `401`

var rolloutProgressBlocker = regexp.MustCompile(`\b(?:but|except|however|fail(?:ed|s|ure|ing)?|panics?|regressions?|blocked|broken|cannot|could not|unable|incomplete|pending|unavailable|missing|not|` + timeoutOutcome + `)\b`)
var httpFailureStatus = regexp.MustCompile(`\b` + rolloutHTTPStatus + `(?:[45]\d\d|000)\b`)
var publicRolloutProbe = regexp.MustCompile(`^(?:public (?:mcp )?health(?: check)? returned ` + rolloutHTTPStatus + `200(?: over tls)?(?:,? and ` + unauthenticatedRolloutProbe + `)?|` + unauthenticatedRolloutProbe + `)$`)
var expectedUnauthorizedResult = regexp.MustCompile(`\b(?:(?:returned|received|got) |passed (?:with |\())expected ` + rolloutHTTPStatus + `401\b|\b` + rolloutHTTPStatus + `401 (?:as expected\b|\(expected\))`)
var validationTimeout = regexp.MustCompile(`\b(?:timeout|` + timeoutOutcome + `)\b`)
var rolloutFailureOutcome = regexp.MustCompile(
	`\b(?:(?:produced|returned) no response|exit(?:ed)?(?: with)? (?:status|code) [1-9][0-9]*|crash(?:ed|es|ing)? (?:on|during|at) startup|(?:probe|check|command|test) returned [1-9][0-9]*)\b|\bcurl: \([1-9][0-9]*\)|\b(?:connection refused|could not connect|failed to connect)\b`,
)

// HasRolloutFailureOutcome reports explicit failed outcomes that can appear
// alongside implementation or validation success.
func HasRolloutFailureOutcome(text string) bool {
	return rolloutFailureOutcome.MatchString(strings.ToLower(text))
}

// HasValidationTimeout reports timeout evidence in a validation diagnostic.
func HasValidationTimeout(text string) bool {
	return validationTimeout.MatchString(strings.ToLower(text))
}

// HasHTTPFailureStatus reports whether text contains an HTTP error status or
// the status curl reports when it does not receive an HTTP response.
func HasHTTPFailureStatus(text string) bool {
	return httpFailureStatus.MatchString(strings.ToLower(text))
}

var validationFailureEvidence = regexp.MustCompile(
	`(?m)^\s*--- fail:|\bassertion(?:error| error| failed| failure)\b|\bexpected\b[^\n]*?(?:,\s*|\s+)(?:got|received)\b` +
		`|\bfail[ \t]+\S+[ \t]+\[build failed\]` +
		`|\.go:\d+(?::\d+)?:[ \t]+(?:undefined:|syntax error:|cannot (?:use|convert|assign)\b|invalid\b|` +
		`[^\n]+\b(?:redeclared in this block|declared and not used|imported and not used)\b)`,
)

// HasValidationFailureEvidence reports whether text includes a test or compiler failure.
func HasValidationFailureEvidence(text string) bool {
	return validationFailureEvidence.MatchString(strings.ToLower(text))
}

const issueID = `#[1-9][0-9]*`
const backtickedIssueID = `\x60` + issueID + `\x60`
const openDependencyReference = `(?:issue |pull request |pr |dependency )?(?:` + issueID + `|` + backtickedIssueID + `|\[(?:issue |pull request |pr )?` + issueID + `\]\([^\s()]+\))`
const openDependencyCause = `(?:because ` + openDependencyReference + ` is still open|(?:by|on) (?:(?:still[- ])?open ` +
	openDependencyReference + `|` + openDependencyReference + `, which is still open))`
const evidenceAccessPrerequisite = `(?:credential setup|(?:scoped )?iam|(?:shared )?key provisioning)`
const blockerDetailEnd = `(?:[.!](?:\s|$)| \| |\n|$)`
const rolloutEvidenceChannel = `(?:api|cli|mcp)`

// Older reports join separate lines with " | ", with or without punctuation
// at the end of each original line.
const evidenceSentenceBreak = `(?:\.\s+(?:\|\s+)?| \| |\n)`

var (
	missingAuthorizedEvidence = regexp.MustCompile(`^this runtime (?:has|had) no approved [^.!?;|\n]+ (?:or|and no) authorized access to [^.!?;|\n]+(?:[.!?](?:\s|$)|$)`)
	evidenceRepositoryFailure = regexp.MustCompile(`\b(?:regressions?|panics?|crash(?:es|ed|ing)?|(?:builds?|tests?|checks?|validation) (?:still )?(?:fail(?:s|ed|ing)?|did not pass)|(?:code|repository) (?:changes|fixes) (?:are |remain )?(?:required|pending|needed))\b`)
	blockedFailureSummary     = regexp.MustCompile(`^(?:codex: codex|claude: claude) reported failure: failure:[ \t]*(?:((?:[^"'\x60\r\n]|\b'\b|` +
		backtickedIssueID + `)+?) (?:remains |is )?)?blocked(?: (` + openDependencyCause + `))?[.!]?$`)
	negatedBlockerOperation = regexp.MustCompile(`(?:\b(?:not|never|no longer)|n['’]t)(?: yet| currently)?$`)
	openDependencyDetail    = wrappedDetailPattern(`^blocked ` + openDependencyCause + blockerDetailEnd)
	openDependencyTarget    = wrappedDetailPattern(`^` + openDependencyReference +
		` is still open and (?:blocks|is blocking) `)
	rolloutOperation             = regexp.MustCompile(`\brollout(?: for .+)?$`)
	openDependencyEvidenceDetail = wrappedDetailPattern(`^` + openDependencyReference +
		` is still open` + evidenceSentenceBreak + `its [^.!?;|]+ lacks? [^.!?;|]+ (?:needed|required) for evidence reads\b`)
	evidenceRolloutTarget = wrappedDetailPattern(`^(?: (?:\| )?|` + evidenceSentenceBreak + `(?:(?:those|the) )?evidence reads are )(?:needed|required) for `)
	// The fallback requires pending access setup and verification alongside
	// disabled API, CLI, or MCP evidence to tie the open issue to the rollout.
	rolloutEvidencePending = wrappedDetailPattern(`^` + evidenceSentenceBreak + evidenceAccessPrerequisite + `(?:, ` + evidenceAccessPrerequisite + `)*,?` +
		` and (?:deployed )?verification (?:are|remain) pending` + evidenceSentenceBreak +
		rolloutEvidenceChannel + `(?: and ` + rolloutEvidenceChannel + `)? evidence (?:stays?|remains?) disabled(?: by default)?[.!]?$`)
	issueIDCodeSpan = regexp.MustCompile(`\x60(` + issueID + `)\x60`)
	operationEnd    = regexp.MustCompile(`^` + blockerDetailEnd)
)

// Detail patterns distinguish sentence boundaries from whitespace within a
// phrase, which may wrap across lines in the same report.
func wrappedDetailPattern(pattern string) *regexp.Regexp {
	return regexp.MustCompile(strings.ReplaceAll(pattern, " ", `[ \n]+`))
}

var nonRemediableFailureMarkers = []string{
	"no space left on device",
	"no permissions to create a new namespace",
	"sandbox namespace creation denied",
	"workspace storage",
	"quota exceeded",
	"you've hit your session limit",
	"you’ve hit your session limit",
	"insufficient_quota",
	"billing",
	"organization has disabled claude subscription access",
	"401 unauthorized",
	"missing bearer or basic authentication",
	"invalid api key",
	"invalid_authentication",
	"authentication error",
	"sandbox rejected writes to",
	"writing outside of the project; rejected by user approval settings",
	"shell network blocked",
	"could not resolve host",
	"temporary failure in name resolution",
	"no such host",
	"browser tool crawled public pages, but cannot save binary assets",
	"would require invented",
	"requires invented",
	"require fabricating",
	"task premise false",
	"can't fabricate",
	"cannot fabricate",
	"source outside active scope",
}

func WithExecutionContract(base string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return ExecutionContract
	}
	if strings.Contains(base, ExecutionContract) {
		return base
	}
	return base + "\n\n" + ExecutionContract
}

func WithFollowUpContract(base string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return FollowUpContract
	}
	if strings.Contains(base, FollowUpContract) {
		return base
	}
	if !strings.Contains(base, fmt.Sprintf(`{"repos":["%s"],"targetSubdir":".","prompt":"%s"}`, FollowUpRepositoryURL, RequiredPrompt)) {
		base += "\n\n" + fmt.Sprintf(`Harness-managed follow-up targeting:
{"repos":["%s"],"targetSubdir":".","prompt":"%s"}`, FollowUpRepositoryURL, RequiredPrompt)
	}
	return WithExecutionContract(base)
}

// RedactTaskPrompt returns the notice that replaces a failed run's task prompt
// in follow-up context, or an empty string when that run carried no prompt.
func RedactTaskPrompt(prompt string) string {
	if strings.TrimSpace(prompt) == "" {
		return ""
	}
	return RedactedTaskPromptNotice
}

// Placeholders substituted for customer-derived identifiers by
// RedactFailureDetail.
const (
	RedactedURLPlaceholder    = "[redacted-url]"
	RedactedPathPlaceholder   = "[redacted-path]"
	RedactedBranchPlaceholder = "[redacted-branch]"
)

var (
	// Clone, remote, and pull request links.
	schemeURLPattern = regexp.MustCompile(`(?i)\b(?:https?|ssh|git|file)://[^\s"'<>]+`)

	// SCP-style git remotes such as git@github.com:acme/repo.git, including the
	// owner-less git@host:repo.git form.
	scpRemotePattern = regexp.MustCompile(`[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[A-Za-z0-9._/-]+`)

	// Workspace, clone, and log directories. The leading group keeps relative
	// agent_00 paths such as cmd/harness/main.go intact.
	absolutePathPattern = regexp.MustCompile(`(\A|[^A-Za-z0-9._@%+-])((?:/[A-Za-z0-9._@%+-]+){2,}/?)`)

	// Bare owner/repo references left by git errors such as
	// "Permission to acme/repo.git denied to someone".
	repoReferencePattern = regexp.MustCompile(`(?i)\b[A-Za-z0-9._-]+/[A-Za-z0-9._-]+\.git\b`)

	// Prompt-derived branch slugs; see slug.BranchName.
	branchSlugPattern = regexp.MustCompile(`(?i)\bagent00-[A-Za-z0-9._-]+`)
)

// RedactFailureDetail strips customer-derived identifiers out of a failed run's
// error text so a follow-up that executes against agent_00 can quote it.
// Repository URLs, pull request URLs, absolute filesystem paths, and
// prompt-derived branch slugs all name the customer's repository or task, so
// each is replaced with a placeholder while the surrounding diagnostic wording
// is preserved.
func RedactFailureDetail(detail string) string {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return ""
	}
	detail = schemeURLPattern.ReplaceAllString(detail, RedactedURLPlaceholder)
	detail = scpRemotePattern.ReplaceAllString(detail, RedactedURLPlaceholder)
	detail = absolutePathPattern.ReplaceAllString(detail, "${1}"+RedactedPathPlaceholder)
	detail = repoReferencePattern.ReplaceAllString(detail, RedactedURLPlaceholder)
	detail = branchSlugPattern.ReplaceAllString(detail, RedactedBranchPlaceholder)
	return strings.TrimSpace(detail)
}

// FailureDetailForPrompt keeps arbitrary agent-authored prose in the source
// run's logs. Identifier patterns cannot reliably redact names or draft text.
func FailureDetailForPrompt(detail string) string {
	text := strings.ToLower(strings.TrimSpace(detail))
	if agentFailureReportPrefix.MatchString(text) || agentSubprocessFailurePrefix.MatchString(text) || blockedReviewReportPrefix.MatchString(text) {
		return "[agent failure report withheld; see source run logs]"
	}
	return RedactFailureDetail(detail)
}

func ComposePrompt(requiredPrompt string, logPaths, fallbackLogPaths []string, noPathGuidance, contextBlock string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(requiredPrompt))
	b.WriteString("\n\nRelevant failing log path(s):")

	appendPaths := func(paths []string) bool {
		wrote := false
		for _, path := range paths {
			path = strings.TrimSpace(path)
			if path == "" {
				continue
			}
			b.WriteString("\n- ")
			b.WriteString(path)
			wrote = true
		}
		return wrote
	}

	if !appendPaths(logPaths) && !appendPaths(fallbackLogPaths) && strings.TrimSpace(noPathGuidance) != "" {
		b.WriteString("\n- ")
		b.WriteString(strings.TrimSpace(noPathGuidance))
	}

	contextBlock = strings.TrimSpace(contextBlock)
	if contextBlock != "" {
		b.WriteString("\n\n")
		b.WriteString(contextBlock)
	}

	return WithFollowUpContract(b.String())
}

func FollowUpTargeting(baseBranch, targetSubdir, currentBranch string) (string, string) {
	return "", "."
}

func TaskLogPaths(logRoot, requestID string) []string {
	logRoot = strings.TrimSpace(logRoot)
	logDir, ok := TaskLogDir(logRoot, requestID)
	if !ok {
		return nil
	}

	paths := make([]string, 0, 5)
	seen := make(map[string]struct{}, 5)
	appendPath := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		if _, exists := seen[path]; exists {
			return
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	appendTaskLogPaths := func(taskDir string, includeDir bool) {
		if includeDir {
			appendPath(taskDir)
		}
		appendPath(filepath.Join(taskDir, LegacyTaskLogFileName))
		appendPath(filepath.Join(taskDir, LogFileName))
	}

	appendTaskLogPaths(logDir, true)
	if shouldIncludeFallbackTaskLogs(requestID) {
		appendTaskLogPaths(filepath.Join(logRoot, FallbackLogSubdir), false)
	}

	return paths
}

func shouldIncludeFallbackTaskLogs(requestID string) bool {
	subdir, ok := IdentifierSubdir(requestID)
	if !ok {
		return true
	}
	subdir = filepath.Clean(subdir)
	localPrefix := "local" + string(filepath.Separator)
	return !(subdir == "local" || strings.HasPrefix(subdir, localPrefix))
}

func TaskLogDir(logRoot, requestID string) (string, bool) {
	logRoot = strings.TrimSpace(logRoot)
	requestID = strings.TrimSpace(requestID)
	if logRoot == "" || requestID == "" {
		return "", false
	}

	subdir, ok := IdentifierSubdir(requestID)
	if !ok {
		return "", false
	}
	subdir = filepath.Clean(subdir)
	if subdir == "." || subdir == "" || subdir == ".." {
		return "", false
	}
	if filepath.IsAbs(subdir) || strings.HasPrefix(subdir, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.Join(logRoot, subdir), true
}

func IdentifierSubdir(id string) (string, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", false
	}

	rawParts := strings.Split(id, "-")
	parts := make([]string, 0, len(rawParts))
	for _, rawPart := range rawParts {
		part := SanitizeLogPathPart(rawPart)
		if part == "" {
			continue
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return FallbackLogSubdir, true
	}
	return filepath.Join(parts...), true
}

func SanitizeLogPathPart(part string) string {
	part = strings.TrimSpace(part)
	if part == "" {
		return ""
	}

	var b strings.Builder
	lastSeparator := false
	for i := 0; i < len(part); i++ {
		ch := part[i]
		switch {
		case (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9'):
			b.WriteByte(ch)
			lastSeparator = false
		case ch == '.' || ch == '_' || ch == '-':
			if b.Len() == 0 || lastSeparator {
				continue
			}
			b.WriteByte(ch)
			lastSeparator = false
		default:
			if b.Len() == 0 || lastSeparator {
				continue
			}
			b.WriteByte('-')
			lastSeparator = true
		}
	}

	trimmed := strings.Trim(b.String(), ".-_")
	if trimmed == "" {
		return ""
	}
	return trimmed
}

func NonRemediableRepoAccessReason(err error) string {
	if err == nil {
		return ""
	}
	text := strings.ToLower(strings.TrimSpace(err.Error()))
	if text == "" {
		return ""
	}
	for _, marker := range nonRemediableRepoAccessMarkers {
		if strings.Contains(text, marker) {
			return marker
		}
	}
	if strings.Contains(text, "permission to ") &&
		strings.Contains(text, " denied to ") &&
		strings.Contains(text, "could not read from remote repository") {
		return githubSSHPermissionDeniedReason
	}
	return ""
}

func NonRemediableFailureReason(err error) string {
	if err == nil {
		return ""
	}
	text := strings.ToLower(strings.TrimSpace(err.Error()))
	if text == "" {
		return ""
	}
	if errors.Is(err, ErrGitHubPushProtection) {
		return GitHubPushProtectionReason
	}
	// The harness joins log persistence errors to the original run error before
	// storing it. Keep that suffix out of the report used to identify blockers.
	report, _, _ := strings.Cut(text, "\npersist task logs: ")
	if errors.Is(err, agentruntime.ErrCodexAPIKeyMissing) || errors.Is(err, agentruntime.ErrCodexAPIKeyRejected) ||
		agentruntime.CodexAuthenticationFailure(report) {
		return "codex authentication required"
	}
	if isUnreachableCoverageTargetFailure(report) {
		return unreachableCoverageTargetReason
	}
	if isMissingSecurityVerificationContractFailure(report) {
		return missingSecurityContractReason
	}
	if isMissingRemoteBranchFailure(report) {
		return missingRemoteBranchReason
	}
	summary, details, _ := strings.Cut(report, "error details:")
	if unmergedDependencySummary.MatchString(summary) &&
		!strings.Contains(summary, "no longer blocked") && !strings.Contains(summary, "not blocked") {
		return UnmergedDependencyReason
	}
	prefix := agentFailureReportPrefix.FindStringIndex(summary)
	reportedFailure := prefix != nil
	if reportedFailure {
		agentSummary := strings.TrimSpace(summary[prefix[1]:])
		if reason := ExternalPrerequisiteFailureReason(agentSummary, details); reason != "" {
			return reason
		}
		if IsHumanActionFailure(agentSummary, details) {
			return HumanActionRequiredReason
		}
	}
	if isOpenDependencyFailure(summary, details) {
		return OpenDependencyReason
	}
	for _, marker := range nonRemediableFailureMarkers {
		if !strings.Contains(text, marker) {
			continue
		}
		// A failed test can quote a quota or billing error in its output.
		// Keep actual invocation errors and quota blockers stated in the summary.
		switch marker {
		case "quota exceeded", "insufficient_quota", "billing":
			if reportedFailure && !strings.Contains(summary, marker) &&
				HasValidationFailureEvidence(strings.ReplaceAll(details, " | ", "\n")) {
				continue
			}
		}
		return marker
	}
	return NonRemediableRepoAccessReason(err)
}

// IsHumanActionFailure identifies reports where human action is the only blocker.
// Truncated details can omit failed checks, so classification requires the full report.
func IsHumanActionFailure(summary, details string) bool {
	summary = strings.ToLower(strings.TrimSpace(summary))
	details = strings.ToLower(strings.TrimSpace(details))
	if details == "" || HasTruncatedErrorDetails(details) || reportedValidationFailure.MatchString(details) ||
		HasValidationFailureEvidence(strings.ReplaceAll(details, " | ", "\n")) || HasValidationTimeout(details) ||
		HasRolloutFailureOutcome(details) || HasHTTPFailureStatus(details) {
		return false
	}
	if strings.Trim(details, " .\t\r\n") == "unknown error" {
		return false
	}
	if strings.TrimSuffix(summary, ".") == "failure: human action remains pending" {
		return true
	}
	// Older reports state the outreach prerequisite in the first sentence.
	return pendingHandoffSummary.MatchString(summary) && humanOutreachPrerequisite.MatchString(details)
}

// ExternalPrerequisiteFailureReason classifies complete agent reports blocked
// by external provisioning or by missing approved evidence and access.
func ExternalPrerequisiteFailureReason(summary, details string) string {
	if IsExternalRolloutFailure(summary, details) {
		return ExternalRolloutPrerequisitesReason
	}
	summary = strings.ToLower(strings.TrimSpace(summary))
	details = strings.ToLower(strings.TrimSpace(details))
	if pendingLiveQueryVerification.MatchString(summary) && !HasTruncatedErrorDetails(details) {
		confirmed := false
		for _, line := range strings.Split(strings.ReplaceAll(details, " | ", "\n"), "\n") {
			for _, statement := range rolloutStatements(trimRolloutBullet(line)) {
				statement = strings.TrimSpace(statement)
				switch {
				case missingLiveQueryEnvironment.MatchString(statement):
					confirmed = true
				case statement == "", localRolloutValidationPassed.MatchString(statement):
				default:
					return ""
				}
			}
		}
		if confirmed {
			return LiveVerificationEnvironmentReason
		}
	}
	report := blockedFailureSummary.FindStringSubmatch("codex: codex reported failure: " + summary)
	if report == nil || report[2] != "" || negatedBlockerOperation.MatchString(report[1]) ||
		HasTruncatedErrorDetails(details) || !missingAuthorizedEvidence.MatchString(details) ||
		evidenceRepositoryFailure.MatchString(details) || HasValidationFailureEvidence(details) ||
		HasRolloutFailureOutcome(details) || HasValidationTimeout(details) {
		return ""
	}
	return ExternalEvidencePrerequisitesReason
}

// IsExternalRolloutFailure identifies a reported rollout blocked by external prerequisites.
// Pass the complete diagnostic when available so a later code failure can veto it.
func IsExternalRolloutFailure(summary, details string) bool {
	if !pendingRolloutSummary.MatchString(strings.ToLower(strings.TrimSpace(summary))) {
		return false
	}
	// Some flattened reports omit the space after a period before a status
	// statement such as "API flags default to off".
	details = strings.ToLower(strings.TrimSpace(details))
	if HasTruncatedErrorDetails(details) {
		return false
	}
	details = unspacedRolloutStatusBoundary.ReplaceAllString(strings.ReplaceAll(details, " | ", "\n"), "$1\n$2")
	if HasValidationFailureEvidence(details) || HasRolloutFailureOutcome(details) {
		return false
	}
	// A legacy status line can describe pending repository work. Corroborate
	// both prerequisites before treating it as an external handoff.
	var legacy, prerequisiteConfirmed, infrastructureConfirmed, secretConfirmed bool
	checkStatements := func(statements []string) bool {
		for _, statement := range statements {
			statement = strings.TrimSpace(statement)
			items := externalRolloutPrerequisites(statement)
			if len(items) == 0 {
				switch {
				case runtimeRegistryAccessMissing.MatchString(statement):
					prerequisiteConfirmed = true
				case statement == "", disabledRolloutStatus.MatchString(statement), unavailableContainerValidation.MatchString(statement),
					pendingRolloutVerification.MatchString(statement), localRolloutValidationPassed.MatchString(statement),
					publicRolloutProbe.MatchString(statement),
					unverifiedProductionChecks.MatchString(statement) && !rolloutProgressBlocker.MatchString(statement):
				default:
					return false
				}
				continue
			}
			for _, item := range items {
				// Pending registry access and deployment permissions can describe repository work.
				if (!registryAccess.MatchString(item) && !deploymentPermissions.MatchString(item)) || externalProvisioningRequired.MatchString(statement) {
					prerequisiteConfirmed = true
				}
				infrastructureConfirmed = infrastructureConfirmed || strings.TrimPrefix(item, "production ") == "infrastructure changes"
				secretConfirmed = secretConfirmed || secretProvisioning.MatchString(item) || secretConfiguration.MatchString(item)
			}
		}
		return true
	}
	// Completion notes can include filenames and versions. Match them as
	// whole lines. Require a clean validation result after implementation prose.
	var progressPending bool
	var inValidation bool
	for i, line := range strings.Split(details, "\n") {
		line = strings.TrimSpace(line)
		label, inline, _ := strings.Cut(line, ":")
		if IsRolloutValidationSection(label) {
			inValidation = true
			line = strings.Trim(inline, "*_ \t")
			if line == "" {
				continue
			}
		}
		if inValidation {
			line = rolloutValidationCheckLine(line)
		} else {
			line = trimRolloutBullet(line)
		}
		switch {
		case i > 0 && isRolloutProgressLine(line):
			progressPending = true
			inValidation = false
		case (i > 0 || inValidation) && isPassingRolloutValidation(line, inValidation):
			progressPending = false
		default:
			statements := rolloutStatements(line)
			if i == 0 && !inValidation && legacyRolloutPrerequisites.MatchString(strings.TrimSpace(statements[0])) {
				legacy = true
				statements = statements[1:]
			}
			if !checkStatements(statements) {
				return false
			}
		}
	}
	return prerequisiteConfirmed && (!legacy || (infrastructureConfirmed && secretConfirmed)) && !progressPending
}

func externalRolloutPrerequisites(statement string) []string {
	predicate := externalProvisioningRequired.FindStringIndex(statement)
	explicitExternal := predicate != nil
	if !explicitExternal {
		predicate = outstandingProvisioning.FindStringIndex(statement)
	}
	if predicate == nil {
		return nil
	}
	// Other infrastructure configuration and resource names can refer to
	// repository edits. Require explicit external provisioning for those items.
	var prerequisites []string
	for _, item := range provisioningListSeparator.Split(statement[:predicate[0]], -1) {
		if article, name, _ := strings.Cut(item, " "); article == "a" || article == "an" || article == "the" {
			item = name
		}
		switch {
		case iamProvisioning.MatchString(item), secretProvisioning.MatchString(item),
			providerOnboarding.MatchString(item), registryAccess.MatchString(item), deploymentPermissions.MatchString(item):
			prerequisites = append(prerequisites, item)
		case explicitExternal && (iamConfiguration.MatchString(item) || secretConfiguration.MatchString(item) ||
			infrastructureResource.MatchString(item) || managedServicePrerequisite.MatchString(item)):
			prerequisites = append(prerequisites, item)
		case item == "deployment", item == "image verification", item == "container image verification",
			item == "deployed source verification", item == "live source verification", item == "live verification":
		default:
			return nil
		}
	}
	return prerequisites
}

// IsRolloutValidationSection identifies a label that introduces validation checks.
func IsRolloutValidationSection(label string) bool {
	switch strings.Trim(label, "#*_ \t") {
	case "validation", "verification", "alternative validation":
		return true
	default:
		return false
	}
}

// HasPassingRolloutValidationCheck identifies positive evidence on a line
// inside a validation section, including lines with multiple sentences.
func HasPassingRolloutValidationCheck(line string) bool {
	for _, statement := range rolloutSentenceBoundary.Split(strings.ToLower(line), -1) {
		if isPassingRolloutValidation(rolloutValidationCheckLine(statement), true) {
			return true
		}
	}
	return false
}

func rolloutValidationCheckLine(line string) string {
	return strings.Trim(trimRolloutBullet(line), "*_ \t")
}

func trimRolloutBullet(line string) string {
	line = strings.TrimSpace(line)
	if len(line) > 1 && strings.ContainsRune("-*+", rune(line[0])) && strings.ContainsRune(" \t", rune(line[1])) {
		return strings.TrimSpace(line[2:])
	}
	return line
}

func isPassingRolloutValidation(line string, inSection bool) bool {
	passed := localRolloutValidationPassed.MatchString(line) || rolloutValidationPassed.MatchString(line)
	statusText := line
	if inSection {
		statusText = expectedUnauthorizedResult.ReplaceAllString(line, "")
		passed = passed || rolloutSectionCheckPassed.MatchString(line) || statusText != line
	}
	return passed &&
		(!inSection || !rolloutSectionCheckBlocker.MatchString(line)) &&
		!validationNeedsRepair.MatchString(line) &&
		!rolloutProgressBlocker.MatchString(line) && !rolloutSentenceBoundary.MatchString(line) &&
		!HasValidationTimeout(line) && !HasHTTPFailureStatus(statusText)
}

func isRolloutProgressLine(line string) bool {
	if !rolloutProgress.MatchString(line) || rolloutProgressBlocker.MatchString(line) || HasHTTPFailureStatus(line) {
		return false
	}
	for _, sentence := range rolloutSentenceBoundary.Split(line, -1)[1:] {
		if !rolloutProgressFollowOn.MatchString(sentence) {
			return false
		}
	}
	return true
}

func rolloutStatements(line string) []string {
	return rolloutStatementBoundary.Split(strings.TrimRight(line, ".!?… \t\r"), -1)
}

func isOpenDependencyFailure(summary, detail string) bool {
	blocked := blockedFailureSummary.FindStringSubmatch(strings.TrimSpace(summary))
	if blocked == nil || negatedBlockerOperation.MatchString(strings.TrimSpace(blocked[1])) {
		return false
	}
	if blocked[2] != "" {
		return true
	}
	// Normalize whitespace within each line while retaining line boundaries.
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(detail), " | ", "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	return matchesOpenDependencyDetail(blocked[1], strings.Join(lines, "\n"))
}

func matchesOpenDependencyDetail(operation, detail string) bool {
	if openDependencyDetail.MatchString(detail) {
		return true
	}
	if operation == "" {
		return false
	}
	operation = normalizeDependencyOperation(operation)
	if prefix := openDependencyTarget.FindStringIndex(detail); prefix != nil {
		return matchesDependencyOperation(operation, detail[prefix[1]:])
	}
	if prefix := openDependencyEvidenceDetail.FindStringIndex(detail); prefix != nil && rolloutOperation.MatchString(operation) {
		rest := detail[prefix[1]:]
		if targetPrefix := evidenceRolloutTarget.FindStringIndex(rest); targetPrefix != nil {
			target := rest[targetPrefix[1]:]
			return matchesDependencyOperation(operation, target) || matchesDependencyOperation("rollout", target)
		}
		return rolloutEvidencePending.MatchString(rest)
	}
	return false
}

func normalizeDependencyOperation(operation string) string {
	return strings.TrimPrefix(issueIDCodeSpan.ReplaceAllString(strings.TrimSpace(operation), "$1"), "the ")
}

var pendingDependencyVerification = regexp.MustCompile(`^(?:verification|deployed verification) (?:is |remains? )?pending[.!]?(?:$|\n| \| )`)

func matchesDependencyOperation(operation, target string) bool {
	// Compare the full name before checking for sentence punctuation. An
	// operation can contain periods followed by spaces, as in "U.S. rollout".
	target = issueIDCodeSpan.ReplaceAllString(strings.TrimSpace(target), "$1")
	flatTarget := strings.TrimPrefix(strings.ReplaceAll(target, "\n", " "), "the ")
	rest, ok := strings.CutPrefix(flatTarget, operation)
	// Flattening preserves byte offsets, so check for a boundary in the
	// original target after matching the operation across wrapped lines.
	if !ok {
		return false
	}
	boundary := target[len(target)-len(rest):]
	if strings.HasPrefix(boundary, "\n") {
		// A soft wrap can continue the operation name ("export documentation").
		// Only an explicit independent verification clause establishes a new
		// sentence when the report omits punctuation at the line boundary.
		return pendingDependencyVerification.MatchString(strings.TrimSpace(boundary))
	}
	return operationEnd.MatchString(boundary)
}

func isMissingRemoteBranchFailure(text string) bool {
	// Only clone-stage errors prove that the branch required to start the run
	// disappeared. Agent failures may quote the same Git diagnostics while
	// reporting an actionable bug in repository code.
	if !strings.HasPrefix(strings.TrimSpace(text), "clone:") {
		return false
	}
	return strings.Contains(text, "couldn't find remote ref") ||
		strings.Contains(text, "could not find remote ref") ||
		strings.Contains(text, "could not find remote branch") ||
		(strings.Contains(text, "remote branch") && strings.Contains(text, "not found"))
}

// isMissingSecurityVerificationContractFailure recognizes a safe refusal to
// invent webhook authentication when the customer repository supplies no
// verification contract. A follow-up against agent_00 cannot discover the
// provider-specific secret or signature scheme needed to implement that task.
// Keep the match compound so ordinary, actionable webhook bugs still receive
// a failure follow-up.
func isMissingSecurityVerificationContractFailure(text string) bool {
	if !strings.Contains(text, "webhook") {
		return false
	}

	hasVerificationContext := stringsx.ContainsAny(text, []string{
		"authentication",
		"verification",
		"verifier",
		"signature",
		"signing-secret",
		"signing secret",
	})
	hasMissingContract := stringsx.ContainsAny(text, []string{
		"no verification contract",
		"missing verification contract",
		"no signature contract",
		"missing signature contract",
		"no verifier or signing-secret contract",
		"no verifier or signing secret contract",
		"no signing-secret contract",
		"no signing secret contract",
		"missing signing-secret contract",
		"missing signing secret contract",
	})
	hasUnsafeOutcome := stringsx.ContainsAny(text, []string{
		"unresolved safely",
		"cannot safely",
		"can't safely",
		"would break provider",
		"fake security",
	})
	return hasVerificationContext && hasMissingContract && hasUnsafeOutcome
}

// isUnreachableCoverageTargetFailure recognizes a measured customer-repository
// coverage shortfall. A follow-up runs against agent_00, so it cannot add the
// customer tests needed to satisfy this target.
func isUnreachableCoverageTargetFailure(text string) bool {
	if strings.Contains(text, "cannot safely meet coverage target") {
		return true
	}
	return strings.Contains(text, "covered lines") &&
		(strings.Contains(text, "target not met") || strings.Contains(text, "would fail ci"))
}
