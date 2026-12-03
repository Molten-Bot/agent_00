package failurefollowup

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestTaskLogDirAndIdentifierValidationBranches(t *testing.T) {
	t.Parallel()

	if got, ok := TaskLogDir("/tmp/logs", " - "); !ok || got != filepath.Join("/tmp/logs", "main") {
		t.Fatalf("TaskLogDir(fallback) = (%q, %v), want fallback path", got, ok)
	}
	if got, ok := TaskLogDir("/tmp/logs", "."); !ok || got != filepath.Join("/tmp/logs", "main") {
		t.Fatalf("TaskLogDir(dot fallback) = (%q, %v), want fallback path", got, ok)
	}

	paths := TaskLogPaths("/tmp/logs", "one---two")
	if len(paths) != 5 || paths[0] != filepath.Join("/tmp/logs", "one", "two") {
		t.Fatalf("TaskLogPaths(collapsed separators) = %#v", paths)
	}
	if paths[3] != filepath.Join("/tmp/logs", FallbackLogSubdir, LegacyTaskLogFileName) {
		t.Fatalf("TaskLogPaths(fallback legacy) = %#v, want fallback legacy path", paths)
	}
	if paths[4] != filepath.Join("/tmp/logs", FallbackLogSubdir, LogFileName) {
		t.Fatalf("TaskLogPaths(fallback current) = %#v, want fallback current path", paths)
	}
}

func TestNonRemediableRepoAccessReasonFallsBackToEmpty(t *testing.T) {
	t.Parallel()

	if got := NonRemediableRepoAccessReason(nil); got != "" {
		t.Fatalf("NonRemediableRepoAccessReason(nil) = %q, want empty", got)
	}
	if got := NonRemediableRepoAccessReason(errors.New("unrelated failure")); got != "" {
		t.Fatalf("NonRemediableRepoAccessReason(unrelated) = %q, want empty", got)
	}
	if got := NonRemediableRepoAccessReason(errors.New(" \n\t ")); got != "" {
		t.Fatalf("NonRemediableRepoAccessReason(empty error text) = %q, want empty", got)
	}
}

func TestNonRemediableFailureReasonRecognizesQuotaAndAllowsNoDelta(t *testing.T) {
	t.Parallel()

	if got := NonRemediableFailureReason(nil); got != "" {
		t.Fatalf("NonRemediableFailureReason(nil) = %q, want empty", got)
	}
	if got := NonRemediableFailureReason(errors.New(" \n\t ")); got != "" {
		t.Fatalf("NonRemediableFailureReason(empty error text) = %q, want empty", got)
	}
	if got := NonRemediableFailureReason(errors.New("codex: ERROR: Quota exceeded. Check your plan and billing details.")); got != "quota exceeded" {
		t.Fatalf("NonRemediableFailureReason(quota) = %q, want %q", got, "quota exceeded")
	}
	if got := NonRemediableFailureReason(errors.New("codex: codex reported failure: Failure: Live Claude task could not create PR. Error details: `Your organization has disabled Claude subscription access for Claude Code · Use an Anthropic API key instead, or ask your admin to enable access`")); got != "organization has disabled claude subscription access" {
		t.Fatalf("NonRemediableFailureReason(Claude subscription disabled) = %q, want %q", got, "organization has disabled claude subscription access")
	}
	if got := NonRemediableFailureReason(errors.New("codex: codex reported failure: Failure: user-portal changes not applied. Error details: sandbox rejected writes to `/home/developer/git/moltenbot/user-portal`: `writing outside of the project; rejected by user approval settings`.")); got != "sandbox rejected writes to" {
		t.Fatalf("NonRemediableFailureReason(sandbox write rejection) = %q, want %q", got, "sandbox rejected writes to")
	}
	if got := NonRemediableFailureReason(errors.New("codex: codex reported failure: Failure: Full site/assets download not completed. Error details: shell network blocked. `wget` failed DNS for `www.kaanawaveco.com`; `curl --resolve` failed connect to port 443. Browser tool crawled public pages, but cannot save binary assets.")); got != "shell network blocked" {
		t.Fatalf("NonRemediableFailureReason(shell network blocked) = %q, want %q", got, "shell network blocked")
	}
	if got := NonRemediableFailureReason(errors.New("clone: run git [clone --single-branch git@github.com:Molten-Bot/forum.git /workspace/repo]: exit status 128 (fatal: unable to access 'https://github.com/Molten-Bot/forum.git/': Could not resolve host: github.com)")); got != "could not resolve host" {
		t.Fatalf("NonRemediableFailureReason(clone DNS failure) = %q, want %q", got, "could not resolve host")
	}
	if got := NonRemediableFailureReason(errors.New("clone: run git [fetch origin feature/topic:refs/remotes/origin/feature/topic]: exit status 128 (fatal: couldn't find remote ref feature/topic)")); got != missingRemoteBranchReason {
		t.Fatalf("NonRemediableFailureReason(missing remote ref) = %q, want %q", got, missingRemoteBranchReason)
	}
	if got := NonRemediableFailureReason(errors.New("codex: codex reported failure: Failure: parser regression. Error details: generated Git output containing `fatal: couldn't find remote ref feature/topic` is not recognized.")); got != "" {
		t.Fatalf("NonRemediableFailureReason(agent-reported missing remote ref) = %q, want actionable failure", got)
	}
	if got := NonRemediableFailureReason(errors.New("codex: codex reported failure: Failure: No June 14 release entry created. Error details: `git-changes-by-day` ran across all repos. `2026-06-14` UTC rows: `0` in every repo. Adding entry would require invented project/note content.")); got != "would require invented" {
		t.Fatalf("NonRemediableFailureReason(invented content) = %q, want %q", got, "would require invented")
	}
	if got := NonRemediableFailureReason(errors.New("task failed because this branch has no delta from `main`; No commits between main and agent00-fix")); got != "" {
		t.Fatalf("NonRemediableFailureReason(no delta) = %q, want empty", got)
	}
	if got := NonRemediableFailureReason(errors.New("claude: claude reported failure: Failure: task premise false, source file no exist. Error details: `site/how-it-works.html` not in repo. Can't fabricate page content from nothing.")); got != "task premise false" {
		t.Fatalf("NonRemediableFailureReason(task premise false) = %q, want %q", got, "task premise false")
	}
	if got := NonRemediableFailureReason(errors.New("codex: codex reported failure: Failure: cannot add pricing copy. Error details: no source pricing content exists in the repository. Cannot fabricate pricing figures.")); got != "cannot fabricate" {
		t.Fatalf("NonRemediableFailureReason(cannot fabricate) = %q, want %q", got, "cannot fabricate")
	}
	if got := NonRemediableFailureReason(errors.New("codex: codex reported failure: Failure: Concept build stopped before planning. Error details: source belongs to a municipal site. Engine supports only medical, dental, law businesses. Source outside active scope.")); got != "source outside active scope" {
		t.Fatalf("NonRemediableFailureReason(source outside active scope) = %q, want %q", got, "source outside active scope")
	}
	if got := NonRemediableFailureReason(errors.New("codex: codex reported failure: Failure: issue target not met. Error details: current code needs 4232 more covered lines for 90%. Setting gate to 90 now would fail CI.")); got != unreachableCoverageTargetReason {
		t.Fatalf("NonRemediableFailureReason(unreachable coverage target) = %q, want %q", got, unreachableCoverageTargetReason)
	}
	if got := NonRemediableFailureReason(errors.New("codex: codex reported failure: Failure: Webhook authentication unresolved safely. Error details: repository has no verifier or signing-secret contract; verification is unimplemented, and guessing would break providers.")); got != missingSecurityContractReason {
		t.Fatalf("NonRemediableFailureReason(missing webhook security contract) = %q, want %q", got, missingSecurityContractReason)
	}
	for _, message := range []string{
		"webhook signature verification rejects valid requests",
		"webhook verifier is unimplemented and must be completed from the documented signing-secret contract",
		"webhook verification is unimplemented and cannot safely be completed without more implementation work",
		"webhook has no verifier and guessing an implementation would create fake security",
		"cannot safely finish unrelated webhook refactor",
		"codex: codex reported failure: Failure: Export broken. Error details: Reproduced the regression described in #72.",
		"codex: codex reported failure: Failure: Export broken. Error details: This code depends on #72, but its changes are already present.",
		"codex: codex reported failure: Failure: Export broken. Error details: The queue stalls waiting for a worker.",
		"codex: codex reported failure: Failure: Export broken. Error details: No longer waiting on #72; parser crashes.",
	} {
		if got := NonRemediableFailureReason(errors.New(message)); got != "" {
			t.Fatalf("NonRemediableFailureReason(%q) = %q, want actionable failure", message, got)
		}
	}
}

func TestInfrastructureFailureDoesNotSpawnAnotherCodingTask(t *testing.T) {
	for _, message := range []string{"clone: No space left on device", "workspace storage /mnt has only 0 MiB free", "bwrap: No permissions to create a new namespace", "Sandbox namespace creation denied"} {
		if NonRemediableFailureReason(errors.New(message)) == "" {
			t.Fatalf("infrastructure failure was treated as code-remediable: %s", message)
		}
	}
}

func TestNonRemediableFailureReasonRecognizesUnmergedPrerequisite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ message, want string }{
		{"codex: codex reported failure: Failure: Delivery blocked by unmerged #12. Error details: Required API is unavailable.", UnmergedDependencyReason},
		{"codex: codex reported failure: Failure: Can't deploy while blocked by unmerged #12.", UnmergedDependencyReason},
		{"claude: claude reported failure: Failure: Blocked by an unmerged pull request `#12`. Error details: Base still lacks the prerequisite.", UnmergedDependencyReason},
		{"codex: codex reported failure: Failure: Git index remains unmerged. Error details: Conflict in a modified file.", ""},
		{"codex: codex reported failure: Failure: Parser rejects valid output. Error details: Fixture says blocked by unmerged #12.", ""},
		{"codex: codex reported failure: Failure: Parser rejected 'blocked by unmerged #12'. Error details: Fix the parser.", ""},
		{"codex: codex reported failure: Failure: Parser can't read 'blocked by unmerged #12'. Error details: Fix the parser.", ""},
		{"git: merge blocked by unmerged #12", ""},
		{"codex: codex reported failure: Failure: No longer blocked by unmerged #12; parser crashes.", ""},
		{"codex: codex reported failure: Failure: Not blocked by unmerged #12; parser crashes.", ""},
	} {
		if got := NonRemediableFailureReason(errors.New(tc.message)); got != tc.want {
			t.Errorf("NonRemediableFailureReason(%q) = %q, want %q", tc.message, got, tc.want)
		}
	}
}

func TestNonRemediableFailureReasonRequiresExternalRolloutEvidence(t *testing.T) {
	t.Parallel()
	const details = "Production IAM access and Secrets Manager provisioning are still outstanding."
	for _, tc := range []struct {
		name    string
		message string
		blocked bool
	}{
		{"codex pending rollout", "codex: codex reported failure: Failure: Production rollout for #42 remains pending. Error details: " + details, true},
		{"leading rollout issue reference", "codex: codex reported failure: Failure: #42 production rollout remains pending. Error details: " + details, true},
		{"incomplete rollout", "codex: codex reported failure: Failure: Production rollout is still incomplete. Error details: " + details, true},
		{"pending infrastructure changes", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Infrastructure changes and Secrets Manager provisioning are outstanding.", false},
		{"pending live verification", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Production IAM access, Secrets Manager provisioning, and live verification are outstanding.", true},
		{"pending rollout with evidence switches", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + " CLI and API evidence switches default to disabled.", true},
		{"claude pending deployment", "claude: claude reported failure: Failure: Production deployment is pending.\nError details: " + details, true},
		{"pending rollout with code defect", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Local build fails in the Secrets Manager adapter.", false},
		{"ambiguous setup and configuration", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: IAM setup and Secrets Manager configuration are outstanding.", false},
		{"IAM configuration with secret provisioning", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Production IAM configuration and Secrets Manager provisioning remain pending.", false},
		{"IAM approval with secret configuration", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: IAM approval and Secrets Manager configuration remain pending.", false},
		{"explicit external provisioning", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: IAM setup and Secrets Manager configuration still require external provisioning.", true},
		{"indefinite article in IAM prerequisite", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: An IAM role requires external provisioning.", true},
		{"indefinite articles in a list", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: A shared Secrets Manager key and a VPC endpoint require external provisioning.", true},
		{"multiple provisioning sentences", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: IAM setup requires external provisioning. Secrets Manager configuration requires external provisioning.", true},
		{"multiple provisioning lines", "claude: claude reported failure: Failure: Production deployment is pending. Error details: IAM approval remains outstanding.\nSecrets Manager provisioning is pending.", true},
		{"multiple provisioning sentences with failed validation", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: IAM approval remains outstanding. Secrets Manager provisioning is pending. Deployment tests failed.", false},
		{"qualified cluster provisioning", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: A production Kubernetes cluster requires external provisioning.", true},
		{"qualified cluster ambiguous status", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: A production Kubernetes cluster remains pending.", false},
		{"qualified cluster with failed validation", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: A production Kubernetes cluster requires external provisioning. Deployment tests failed.", false},
		{"explicit provisioning of other resources", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Production DNS records, TLS certificates, and database credentials require external provisioning.", true},
		{"explicit provisioning of cloud services and access", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Production ECS, CloudWatch, and authorized Vault access require external provisioning.", true},
		{"cloud access status without external provisioning", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Production ECS, CloudWatch, and authorized Vault access remain pending.", false},
		{"ambiguous provisioning of other resources", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Production DNS records and TLS certificates remain pending.", false},
		{"explicit provisioning alongside repository edits", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: VPC endpoints and migration fixes require external provisioning.", false},
		{"explicit provisioning with failed validation", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Production DNS records require external provisioning. Deployment tests failed.", false},
		{"secret only requires external provisioning", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: The shared Secrets Manager key still requires external provisioning.", true},
		{"secret only remains outstanding", "claude: claude reported failure: Failure: Production deployment is pending. Error details: Secrets Manager provisioning remains outstanding.", true},
		{"IAM only is pending", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Production IAM approval is still pending.", true},
		{"secret configuration alone is ambiguous", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Secrets Manager configuration is pending.", false},
		{"verification alone is not provisioning", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Live verification remains pending.", false},
		{"single confirmed prerequisite with failed test", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: The shared Secrets Manager key requires external provisioning. Deployment tests failed.", false},
		{"infrastructure configuration work", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: IAM policies and Secrets Manager configuration still require infrastructure work.", false},
		{"legacy rollout without corroboration", "codex: codex reported failure: Failure: #42 production rollout remains incomplete. Error details: Infrastructure changes, shared Secrets Manager key, and live verification remain pending. API and MCP evidence switches default to off.", false},
		{"legacy rollout with only passing validation", "codex: codex reported failure: Failure: Production rollout remains incomplete. Error details: Infrastructure changes, shared Secrets Manager key, and live verification remain pending.\nValidation passed for unit tests.", false},
		{"legacy rollout with only secret confirmed", "codex: codex reported failure: Failure: #42 production rollout remains incomplete. Error details: Infrastructure changes, shared Secrets Manager key, and live verification remain pending. API and MCP evidence switches default to off.\nThe shared Secrets Manager key requires external provisioning.", false},
		{"legacy rollout with only infrastructure confirmed", "codex: codex reported failure: Failure: Production rollout remains incomplete. Error details: Infrastructure changes, shared Secrets Manager key, and live verification remain pending. Infrastructure changes require external provisioning.", false},
		{"legacy rollout with both prerequisites confirmed", "codex: codex reported failure: Failure: #42 production rollout remains incomplete. Error details: Infrastructure changes, shared Secrets Manager key, and live verification remain pending. API and MCP evidence switches default to off.\nThe shared Secrets Manager key requires external provisioning.\nProduction infrastructure changes require external provisioning.", true},
		{"legacy rollout with corroboration and failed validation", "codex: codex reported failure: Failure: Production rollout remains incomplete. Error details: Infrastructure changes, shared Secrets Manager key, and live verification remain pending. Infrastructure changes and the shared Secrets Manager key require external provisioning.\nDeployment tests failed.", false},
		{"logged prerequisites with failed checks", "codex: codex reported failure: Failure: Production rollout remains incomplete. Error details: Infrastructure changes, shared Secrets Manager key, and live verification remain pending. API and MCP evidence switches default to off. Deployment tests failed.", false},
		{"legacy prerequisites without verification", "codex: codex reported failure: Failure: Production rollout remains incomplete. Error details: Infrastructure changes and shared Secrets Manager key remain pending. API and MCP evidence switches default to off.", false},
		{"logged rollout with explicit provisioning", "codex: codex reported failure: Failure: #42 production rollout remains incomplete. Error details: Infrastructure changes, shared Secrets Manager key, and live verification still require external provisioning. API and MCP evidence switches default to off.", true},
		{"pending rollout with defaults status", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + " API and MCP flags default to off.", true},
		{"pending rollout with joined defaults status", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + " | API and MCP flags default to off.", true},
		{"pending rollout with joined unpunctuated details", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Production IAM access and Secrets Manager provisioning are still outstanding | API flags default to off", true},
		{"pending rollout with unspaced sentence boundary", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Production IAM access and Secrets Manager provisioning are still outstanding.API flags default to off", true},
		{"pending rollout with flag regression", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + " Due to a regression API flags default to off.", false},
		{"pending rollout with failure after joined status", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + " | API flags default to off | Deployment tests fail", false},
		{"pending rollout with later test failure", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + " Deployment tests fail.", false},
		{"test failure after defaults status", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + " API and MCP flags default to off.\nDeployment tests fail.", false},
		{"pending code changes for both services", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Fixes to IAM and Secrets Manager adapters remain pending.", false},
		{"infrastructure code changes", "codex: codex reported failure: Failure: Production rollout remains incomplete. Error details: Infrastructure adapter changes and Secrets Manager provisioning are outstanding.", false},
		{"infrastructure changes without secret provisioning", "codex: codex reported failure: Failure: Production rollout remains incomplete. Error details: Infrastructure changes and live verification are outstanding.", false},
		{"incomplete rollout with failed tests", "codex: codex reported failure: Failure: #42 production rollout remains incomplete. Error details: IAM approval and Secrets Manager setup are pending. CLI evidence switches default off. Deployment tests failed.", false},
		{"pending infrastructure work but code defect caused failure", "codex: codex reported failure: Failure: Local build fails in the deployment package. Error details: " + details, false},
		{"quoted diagnostic", "codex: codex reported failure: Failure: Rollout parser rejects a valid report. Error details: `Production rollout remains pending. Error details: " + details + "`", false},
		{"resolved provisioning", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: IAM access and Secrets Manager provisioning are complete. Local tests fail.", false},
		{"resolved provisioning and pending fixes in one sentence", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: IAM access and Secrets Manager provisioning are complete, but adapter fixes remain outstanding.", false},
		{"pending fixes named for provisioning", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: IAM permissions validation and Secrets Manager key parsing fixes remain outstanding.", false},
		{"only one prerequisite outstanding", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Secrets Manager provisioning is complete, but IAM access and deployed source verification remain pending.", false},
		{"resource names alone", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Scoped IAM and shared Secrets Manager key are pending.", false},
		{"provisioning and verification outstanding", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Scoped IAM approval, shared Secrets Manager key provisioning, and deployed source verification remain outstanding.", true},
		{"outstanding prerequisites in reverse order", "claude: claude reported failure: Failure: Production deployment is still pending. Error details: Shared Secrets Manager key provisioning and scoped IAM access are pending.", true},
		{"reported provisioning with missing container runtime", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: Scoped IAM and shared reference key still require external provisioning. Service flags default off. Docker-backed integration tests could not run because no container runtime was available.", true},
		{"container tests ran and failed", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + " Docker-backed integration tests failed after startup.", false},
		{"unit validation with failed smoke check", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + "\nValidation passed for unit tests; smoke check returned HTTP 500.", false},
		{"unit validation with failed smoke check after comma", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + "\nValidation passed for unit tests, and smoke check returned HTTP/1.1 503.", false},
		{"unit validation with nonzero probe exit", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + "\nValidation passed for unit tests, and readiness probe exited with status 1.", false},
		{"unit validation with zero probe exit", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + "\nValidation passed for unit tests, and readiness probe exited with status 0.", true},
		{"implementation progress with a startup defect", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + "\nAdded the readiness endpoint, which returns HTTP 500 on startup.\nValidation passed for unit tests.", false},
		{"implementation progress with a startup crash", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + "\nImplemented the endpoint, which crashes on startup.\nValidation passed for unit tests.", false},
		{"implementation progress with a startup timeout", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + "\nImplemented the endpoint, which timed out during startup.\nValidation passed for unit tests.", false},
		{"implementation progress with timeout configuration", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + "\nImplemented startup timeout configuration.\nValidation passed for unit tests.", true},
		{"legacy truncated diagnostics", "codex: codex reported failure: Failure: Production rollout remains pending. Error details: " + details + " | [error details truncated]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := ""
			if tc.blocked {
				want = ExternalRolloutPrerequisitesReason
			}
			if got := NonRemediableFailureReason(errors.New(tc.message)); got != want {
				t.Errorf("NonRemediableFailureReason() = %q, want %q", got, want)
			}
		})
	}
}

func TestNonRemediableFailureReasonRecognizesOpenPrerequisite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ message, want string }{
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: #72 is still open and blocks the export.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: The release of v1.2 is blocked. Error details: #72 is still open and is blocking the release of v1.2. Verification is pending.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: U.S. rollout for v1.2 is blocked. Error details: #72 is still open and blocks the U.S. rollout for v1.2. Verification is pending.", OpenDependencyReason},
		{"claude: claude reported failure: Failure: Import is blocked.\nError details: Blocked by issue `#72`, which is still open.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: [#72](https://github.com/example/project/issues/72) is still open and blocks the export.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: Blocked because [issue #72](https://github.com/example/project/issues/72) is still open.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Production rollout for `#81` remains blocked. Error details: #72 is still open and blocks the production rollout for #81.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Production rollout for `#81` remains blocked because #72 is still open.", OpenDependencyReason},
		{"claude: claude reported failure: Failure: Blocked by open issue `#72`. Error details: Upstream changes are pending.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Export blocked by open issue #72. Error details: Upstream changes are pending.", OpenDependencyReason},
		{"claude: claude reported failure: Failure: Export blocked. Error details: #72 is still open and blocks the export.", OpenDependencyReason},
		{"claude: claude reported failure: Failure: Blocked.\nError details: Blocked by open issue `#72`. Upstream changes are pending.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: #72 is still open and blocks the export | Verification is pending.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: Blocked by open issue #72 | Verification is pending.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: #72 is still open and blocks the export documentation | Fix the export parser.", ""},
		{"codex: codex reported failure: Failure: Blocked. Error details: #72 is still open.", ""},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks account metadata needed for evidence reads. Those evidence reads are required for the rollout.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks account metadata needed for evidence reads required for production rollout for `#81`.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks service metadata and client settings needed for evidence reads. Credential setup and verification remain pending. API and CLI evidence stay disabled by default.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. | Its proposed configuration lacks account metadata needed for evidence reads. | Those evidence reads are required for the rollout.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Production rollout remains blocked. Error details: #72 is still open | Its proposed configuration lacks account metadata needed for evidence reads. | Credential setup and verification remain pending. API and MCP evidence stay disabled by default.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Production rollout remains blocked. Error details: #72 is still open\nIts proposed configuration lacks account metadata needed for evidence reads required for the rollout.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Production rollout remains blocked. Error details: #72 is still open\nIts proposed configuration lacks\naccount metadata needed for evidence reads\nCredential setup and verification remain pending\nAPI and MCP evidence stay disabled by default.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open and blocks the production\nrollout for #81\nVerification is pending.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open and blocks the production\nrollout for #82\nVerification is pending.", ""},
		{"codex: codex reported failure: Failure: Production rollout remains blocked. Error details: #72 is still open. Its proposed configuration lacks account metadata needed for evidence reads. Credential setup and verification remain pending | API evidence stays disabled by default.", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Production rollout remains blocked. Error details: #72 is still open | Its proposed configuration lacks account metadata needed for evidence reads. | A parser panic blocks deployment. API evidence stays disabled by default.", ""},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks service metadata needed for evidence reads. Credential setup and verification remain pending. Optional audit evidence stays disabled by default.", ""},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks service metadata needed for evidence reads. Credential setup and verification remain pending. Audit evidence stays disabled by default.", ""},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks service metadata needed for evidence reads. Scoped IAM, shared key provisioning, and deployed verification remain pending. API and CLI evidence stay disabled by default.\npersist task logs: sync terminal.log: invalid argument\nsync term: invalid argument", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Blocked by open issue #72.\npersist task logs: sync terminal.log: invalid argument", OpenDependencyReason},
		{"codex: codex reported failure: Failure: Export remains blocked.\npersist task logs: Error details: #72 is still open and blocks the export.", ""},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks service metadata needed for evidence reads. A fix for the parser crash remains pending. Audit evidence stays disabled by default.", ""},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks service metadata needed for evidence reads. The rollout fails with a parser panic. API evidence stays disabled by default.", ""},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks account metadata needed for evidence reads. The rollout fails with a parser panic.", ""},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks account metadata needed for evidence reads required for production rollout for #82.", ""},
		{"codex: codex reported failure: Failure: Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks the site list and account metadata needed for evidence reads. Deployment checks remain pending.", ""},
		{"codex: codex reported failure: Failure: Production rollout for `#81` remains blocked. Error details: #72 is still open and blocks the production rollout for `#811`.", ""},
		{"codex: codex reported failure: Failure: Parser rejects `Blocked by open issue #72`. Error details: Fix the parser.", ""},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: #72 is still open.", ""},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: #72 is still open and blocks the import. The export fails with a parser panic.", ""},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: #72 is still open and is blocking the export documentation.", ""},
		{"codex: codex reported failure: Failure: Production rollout remains blocked. Error details: #72 is still open. Its proposed documentation lacks examples needed for onboarding.", ""},
		{"codex: codex reported failure: Failure: Export of rollout logs remains blocked. Error details: #72 is still open. Its proposed configuration lacks account metadata needed for evidence reads. The export fails with a parser panic.", ""},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: #72 is still open. The export fails with a parser panic.", ""},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: [#72](https://github.com/example/project/issues/72) is still open. The export fails with a parser panic.", ""},
		{"codex: codex reported failure: Failure: Parser crashes. Error details: #72 is still open.", ""},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: Fixture says #72 is still open and blocks the export.", ""},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: #72 is still open but unrelated.", ""},
		{"codex: codex reported failure: Failure: Export is no longer blocked. Error details: #72 is still open and blocks the export.", ""},
		{"codex: codex reported failure: Failure: Export not blocked by open issue #72. Error details: Fix the export parser.", ""},
		{"codex: codex reported failure: Failure: Export isn't blocked by open issue #72. Error details: Fix the export parser.", ""},
		{"codex: codex reported failure: Failure: Export not yet blocked by open issue #72. Error details: Fix the export parser.", ""},
		{"codex: codex reported failure: Failure: Export no longer blocked by open issue #72. Error details: Fix the export parser.", ""},
		{"codex: codex reported failure: Failure: Export blocked. Error details: #72 is still open and blocks the import. The export fails with a parser panic.", ""},
		{"codex: codex reported failure: Failure: Parser rejects 'Export remains blocked'. Error details: #72 is still open and blocks the export.", ""},
		{"codex: codex reported failure: Failure: Export remains blocked. Error details: Sample data is invalid.", ""},
		{"git: Failure: Export remains blocked. Error details: #72 is still open and blocks the export.", ""},
	} {
		if got := NonRemediableFailureReason(errors.New(tc.message)); got != tc.want {
			t.Errorf("NonRemediableFailureReason(%q) = %q, want %q", tc.message, got, tc.want)
		}
	}
}

func TestDependencyOperationDoesNotEndAtSoftWrap(t *testing.T) {
	t.Parallel()
	for _, target := range []string{
		"export\ndocumentation. Fix the export parser.",
		"export\nconfiguration. Fix the export parser.",
		"export\nlogs. Fix the export parser.",
	} {
		message := "codex: codex reported failure: Failure: Export remains blocked. Error details: #72 is still open and blocks the " + target
		if got := NonRemediableFailureReason(errors.New(message)); got != "" {
			t.Fatalf("reason = %q, want repair eligible: %s", got, message)
		}
	}
}

func TestExternalRolloutRejectsMixedProbeResults(t *testing.T) {
	t.Parallel()
	for _, result := range []string{
		"Validation passed for unit tests, and readiness probe returned 1.",
		"Validation passed for unit tests, and smoke check returned 2.",
		"Implemented the endpoint, which crashes on startup.\nValidation passed for unit tests.",
		"Implemented the endpoint.\nValidation passed for unit tests.\nValidation:\n- curl: (7) Failed to connect to localhost port 8080.",
	} {
		if IsExternalRolloutFailure("Failure: Production rollout remains pending.",
			"Scoped IAM and shared reference key still require external provisioning.\n"+result) {
			t.Errorf("mixed result suppressed repair: %s", result)
		}
	}
}

func TestExternalRolloutRecognizesDeploymentAccessPrerequisites(t *testing.T) {
	t.Parallel()
	const dev = "Failure: Dev deployment and image verification remain pending."
	const prod = "Failure: Production rollout remains pending."
	for _, tc := range []struct {
		name, summary, details string
		blocked                bool
	}{
		{"runtime lacks access", dev, "The assigned runtime lacks registry authorization. Container tooling is unavailable in this runtime. Local checks passed.", true},
		{"runtime access and tooling unavailable", dev, "Registry authorization and container tooling are unavailable in the assigned runtime. All repository checks passed.", true},
		{"unscoped access and tooling unavailable", dev, "Registry authorization and container tooling are unavailable. All repository checks passed.", false},
		{"registry access pending alone", dev, "Registry access is pending. All repository checks passed.", false},
		{"pending registry access with runtime evidence", dev, "Registry access is pending. The assigned runtime lacks registry credentials. All repository checks passed.", true},
		{"explicit external registry access", dev, "Registry access requires external provisioning. All repository checks passed.", true},
		{"bulleted prerequisites", dev, "- The assigned runtime lacks registry authorization.\n  * Container tooling is unavailable.\n+ All repository checks passed.", true},
		{"bulleted failed check", dev, "- The assigned runtime lacks registry authorization.\n- Deployment integration tests failed.", false},
		{"provider onboarding", prod, "Repository checks passed. Provider onboarding, deployment permissions, and image verification are pending.", true},
		{"permissions alone", prod, "Deployment permissions are pending. All repository checks passed.", false},
		{"permissions and verification only", dev, "Dev deployment permissions and image verification are pending. Repository checks passed.", false},
		{"explicit external permissions", prod, "Production deployment permissions require external provisioning. Repository checks passed.", true},
		{"permissions with separate onboarding evidence", prod, "Deployment permissions are pending. External provider onboarding is outstanding. Repository checks passed.", true},
		{"missing tooling only", dev, "Container tooling is unavailable. Local checks passed.", false},
		{"transient registry error", dev, "Image verification remains pending. Registry request timed out. Local checks passed.", false},
		{"deployment config fixes", prod, "Fixes to provider onboarding and deployment permissions are pending. Local checks passed.", false},
		{"compiler failure", dev, "The runtime has no registry credentials. | All repository checks passed. | deploy.go:21: undefined: deploy", false},
		{"truncated report", dev, "The runtime has no registry credentials." + TruncatedErrorDetails, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsExternalRolloutFailure(tc.summary, tc.details); got != tc.blocked {
				t.Fatalf("IsExternalRolloutFailure() = %t, want %t", got, tc.blocked)
			}
		})
	}
}

func TestExternalRolloutWithPublicProbeEvidence(t *testing.T) {
	t.Parallel()
	const summary = "Failure: Production rollout remains pending."
	const prerequisites = "Production ECS, CloudWatch, and authorized Vault access require external provisioning."
	const probes = "Public MCP health returned HTTP/1.1 200 over TLS, and unauthenticated initialization returned HTTP/1.1 401."
	const pending = "Production worker connectivity, root cause, and authenticated data retrieval remain unverified."
	for _, tc := range []struct {
		name, details string
		blocked       bool
	}{
		{"flat report", prerequisites + " " + probes + " " + pending, true},
		{"joined report", prerequisites + " | " + probes + " | " + pending, true},
		{"CRLF report", prerequisites + "\r\n" + probes + "\r\n" + pending, true},
		{"separate probe sentences", prerequisites + "\nPublic health check returned HTTP 200. Unauthenticated MCP initialization returned HTTP 401.\n" + pending, true},
		{"authenticated initialization", prerequisites + " " + strings.Replace(probes, "unauthenticated", "authenticated", 1), false},
		{"public health fails", prerequisites + " " + strings.Replace(probes, "200", "503", 1), false},
		{"unauthenticated initialization fails unexpectedly", prerequisites + " " + strings.Replace(probes, "401", "500", 1), false},
		{"additional local failure", prerequisites + " " + probes + " " + pending + " Local integration tests failed.", false},
		{"unverified code changes", prerequisites + " " + probes + " Production adapter fixes remain unverified.", false},
		{"adapter code changes mentioning connectivity", prerequisites + " " + probes + " Production adapter fixes for connectivity remain unverified.", false},
		{"unverified tests", prerequisites + " " + probes + " Production adapter test verification remains unverified.", false},
		{"no external prerequisite", probes + " " + pending, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsExternalRolloutFailure(summary, tc.details); got != tc.blocked {
				t.Fatalf("IsExternalRolloutFailure() = %t, want %t", got, tc.blocked)
			}
		})
	}
}
