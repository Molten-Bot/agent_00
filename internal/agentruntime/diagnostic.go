package agentruntime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Molten-Bot/agent_00/internal/execx"
)

const DiagnosticSource = "/opt/agent00/source"

// DiagnosticCodex uses a fresh home. Only the parent CLI receives provider auth.
func DiagnosticCodex(home, log string) execx.Command {
	policy := fmt.Sprintf(`permissions.diagnostic={filesystem={":minimal"="read",%q="read",%q="read"},network={enabled=false}}`, DiagnosticSource, log)
	args := []string{"exec", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check", "-c", `approval_policy="never"`, "-c", `default_permissions="diagnostic"`, "-c", policy, "-c", `web_search="disabled"`, "-c", "mcp_servers={}", "-c", `shell_environment_policy.inherit="none"`, "-c", `shell_environment_policy.set={PATH="/usr/bin:/bin"}`}
	for _, feature := range []string{"apps", "plugins", "hooks", "browser_use", "computer_use", "multi_agent", "multi_agent_v2"} {
		args = append(args, "--disable", feature)
	}
	args = append(args, "-o", filepath.Join(home, "finding"), "-")
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + home, "CODEX_HOME=" + home}

	return execx.Command{Name: "/usr/local/bin/codex", Dir: DiagnosticSource, Args: args, Env: env, OmitFailureDetails: true, Stdin: fmt.Sprintf("Inspect the ordered trusted events at %s. Trace the earliest failed operation in this source tree. Separate queue latency from cause. Return JSON only with fields ownership (harness, customer, unknown), event (1-based index), source (manifest-relative file). Only classify a required executable directly observed missing in preflight as a harness fault.", log)}
}

// PrepareDiagnosticAuth copies only short-lived worker credentials. Diagnostics
// never refresh or modify the operator's persistent login.
func PrepareDiagnosticAuth(cmd *execx.Command, home string) error {
	if CodexAPIKeyMode() {
		key, err := codexAPIKey()
		if err != nil {
			return err
		}
		cmd.Env = append(cmd.Env, "CODEX_API_KEY="+key)
		return nil
	}
	primary, err := CodexHome(nil)
	if err != nil {
		return err
	}
	homes, err := SignedInHomes(primary)
	if err != nil {
		return err
	}
	for _, profile := range homes {
		login, err := workerLogin(profile)
		if err == nil && login != nil {
			return os.WriteFile(filepath.Join(home, "auth.json"), login.credential, 0600)
		}
	}
	return errors.New("diagnostic worker login unavailable")
}
