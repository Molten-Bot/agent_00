package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/Molten-Bot/agent_00/internal/config"
)

var (
	exactFileDirective = regexp.MustCompile(
		"(?im)(?:^|[.!?][ \t]+)[ \t]*(?:(?:then )?(?:create|write|replace) (?:the file )?(`[a-z0-9_./-]+`|[a-z0-9_./-]+)" +
			" (?:containing|with) (?:exactly (?:(?:the single|a single|one) line (?:(?:containing|with) )?)?|(?:the single|a single|one) line (?:containing|with) )" +
			"(?:(?:the )?literal word )?(?:`([^`\\r\\n]*)`|\"([^\"\\\\\\r\\n]*)\"|([a-z0-9_-]+))" +
			" (?:followed by|and) (?:(?:a single|a|an|one|single) )?`?(lf|crlf|(?:final |trailing )?newline)`?" +
			"|the required repair is to replace `?([a-z0-9_-]+)`? with `?([a-z0-9_-]+)`?" +
			"|flag ([a-z0-9_-]+) on line 1 of (`[a-z0-9_./-]+`|[a-z0-9_./-]+) and require `?([a-z0-9_-]+)`?)",
	)
	exactFileDeletion = regexp.MustCompile(`(?im)(?:^|[.!?][ \t]+)[ \t]*(?:then )?(?:delete|remove) (?:the file )?` + "`?([a-z0-9_./-]+)`?(?: only)?[ \t]*(?:before (?:committing|commit|submission|submitting)|before the final diff)?(?:[.]|$)")
	// Check the terminator separately so adjacent matches can share a boundary.
	exactFileDirectiveEnd = regexp.MustCompile(`^(?:\.(?:[[:space:]]|$)|[ \t]*\r?\n|$)`)
	exactFileListPrefix   = regexp.MustCompile(`^(?:[-+*]|[0-9]{1,9}[.)])[ \t]+`)
	exactFileFence        = regexp.MustCompile("^(`{3,}|~{3,})(.*)$")
	exactFileCodeIndent   = regexp.MustCompile(`^(?: {4}| {0,3}\t)`)
)

type exactFileRequirement struct {
	name, expected string
	replaces       string
	deleted        bool
}

// exactFileMismatch keeps the expected bytes out of the published finding and receipt.
type exactFileMismatch struct {
	finding        reviewFinding
	expected       string
	endingMismatch exactEndingMismatch
}

type exactEndingMismatch uint8

const (
	exactEndingUnconfirmed exactEndingMismatch = iota
	exactMissingLF
	exactCRLFInsteadOfLF
)

type exactFileReviewScope uint8

const (
	exactFileReviewUnchanged exactFileReviewScope = iota
	exactFileReviewMismatch
	exactFileReviewExtended
	exactFileReviewVerified = 1 << 2
)

const exactFilePolicyFindingTitle = "Restore the exact file content specified in the captured review instructions, including its required line ending"
const exactFilePublicFindingTitle = "Check the file against the exact content requirement, including its line ending"

func exactFileDigest(expected string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(expected)))
}

func exactFileTaskPrompt(cfg config.Config) string {
	if w := cfg.Workflow; w != nil {
		if w.OriginalInputPrompt != "" {
			return w.OriginalInputPrompt
		}
		// Older app runs saved the combined prompt in the workflow snapshot.
		if cfg.GitHubIssue == nil && w.DefaultApplied && !w.IsDefaultExecution() && w.Instructions == cfg.Prompt {
			prompt, _, _ := strings.Cut(cfg.Prompt, config.InputWorkflowInstructionsSeparator)
			return prompt
		}
	}
	return cfg.Prompt
}

func exactFileReviewDirectives(cfg config.Config) (requirements, policy []exactFileRequirement) {
	requirements = parseExactFileDirectives(exactFileTaskPrompt(cfg), cfg.TargetSubdir)
	if cfg.Workflow != nil {
		policy = parseExactFileRequirements(cfg.Workflow.ReviewAgent.Instructions, cfg.TargetSubdir, true)
	}
	return requirements, policy
}

func parseExactFileDirectives(prompt, targetSubdir string) []exactFileRequirement {
	var requirements []exactFileRequirement
	byPath := make(map[string]int)
	for _, directive := range parseExactFileRequirements(prompt, targetSubdir, false) {
		// A later write to the same path specifies the final committed bytes.
		if index, ok := byPath[directive.name]; ok {
			requirements[index] = directive
			continue
		}
		byPath[directive.name] = len(requirements)
		requirements = append(requirements, directive)
	}
	return slices.DeleteFunc(requirements, func(requirement exactFileRequirement) bool { return requirement.deleted })
}

func exactFileProse(prompt string) string {
	var prose strings.Builder
	var fence string
	var fenceListIndent int
	var htmlComment bool
	for line := range strings.SplitSeq(prompt, "\n") {
		for {
			if htmlComment {
				if end := strings.Index(line, "-->"); end >= 0 {
					line = line[end+3:]
					htmlComment = false
					continue
				}
				line = ""
				break
			}
			start := strings.Index(line, "<!--")
			if start < 0 {
				break
			}
			line = line[:start] + line[start+4:]
			if end := strings.Index(line, "-->"); end >= 0 {
				line = line[:start] + line[end+3:]
				continue
			}
			line = line[:start]
			htmlComment = true
			break
		}
		if htmlComment {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			// Closing fences may be indented relative to the list item.
			relative := line[min(indent, fenceListIndent):]
			if !exactFileCodeIndent.MatchString(relative) &&
				strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if exactFileCodeIndent.MatchString(line) {
			continue
		}
		listPrefix := exactFileListPrefix.FindString(trimmed)
		line = trimmed[len(listPrefix):]
		if strings.HasPrefix(line, ">") {
			continue
		}
		if match := exactFileFence.FindStringSubmatch(line); match != nil &&
			(match[1][0] == '~' || !strings.ContainsRune(match[2], '`')) {
			fence = match[1]
			fenceListIndent = 0
			if listPrefix != "" {
				fenceListIndent = indent + len(listPrefix)
			}
			continue
		}
		prose.WriteString(line)
		prose.WriteByte('\n')
	}
	return prose.String()
}

func parseExactFileRequirements(prompt, targetSubdir string, allowRelativeRepair bool) []exactFileRequirement {
	prompt = exactFileProse(prompt)
	type event struct {
		start  int
		match  []int
		delete bool
	}
	var events []event
	for _, match := range exactFileDirective.FindAllStringSubmatchIndex(prompt, -1) {
		if !exactFileDirectiveEnd.MatchString(prompt[match[1]:]) {
			continue
		}
		events = append(events, event{start: match[0], match: match})
	}
	for _, match := range exactFileDeletion.FindAllStringSubmatchIndex(prompt, -1) {
		events = append(events, event{start: match[0], match: match, delete: true})
	}
	slices.SortFunc(events, func(a, b event) int { return a.start - b.start })
	var requirements []exactFileRequirement
	for _, item := range events {
		if item.delete {
			start, end := item.match[2], item.match[3]
			rawName := strings.Trim(prompt[start:end], "`")
			name := strings.TrimPrefix(rawName, "./")
			if fs.ValidPath(name) && name != "." {
				requirements = append(requirements, exactFileRequirement{name: path.Join(filepath.ToSlash(targetSubdir), name), deleted: true})
			}
			continue
		}
		match := item.match
		group := func(n int) string {
			start, end := match[2*n], match[2*n+1]
			if start < 0 {
				return ""
			}
			return prompt[start:end]
		}
		if previous := group(6); previous != "" {
			if allowRelativeRepair {
				requirements = append(requirements, exactFileRequirement{replaces: strings.Trim(group(6), "`"), expected: strings.Trim(group(7), "`")})
			}
			continue
		}
		rawName := group(1)
		previous := group(8)
		if previous != "" {
			if !allowRelativeRepair {
				continue
			}
			rawName = group(9)
		}
		name := strings.TrimPrefix(strings.Trim(rawName, "`"), "./")
		if !fs.ValidPath(name) || name == "." {
			continue
		}
		name = path.Join(filepath.ToSlash(targetSubdir), name)
		if previous != "" {
			requirements = append(requirements, exactFileRequirement{name: name, replaces: previous, expected: group(10)})
			continue
		}
		expected := group(2) + group(3) + group(4)
		if strings.EqualFold(group(5), "CRLF") {
			expected += "\r"
		}
		requirements = append(requirements, exactFileRequirement{name: name, expected: expected + "\n"})
	}
	return requirements
}

func exactFilePolicyOverrides(directives, requirements []exactFileRequirement) map[string]string {
	overrides := make(map[string]string)
	// Workflow instructions follow the defaults in a composed policy.
	for _, directive := range directives {
		if directive.deleted {
			continue
		}
		if directive.replaces == "" {
			overrides[directive.name] = directive.expected
			continue
		}
		// Apply a replacement only when the literal and any specified path
		// identify one exact task requirement.
		var match exactFileRequirement
		for _, requirement := range requirements {
			literal := strings.TrimSuffix(strings.TrimSuffix(requirement.expected, "\n"), "\r")
			if literal == directive.replaces && (directive.name == "" || directive.name == requirement.name) {
				if match.name != "" {
					match = exactFileRequirement{}
					break
				}
				match = requirement
			}
		}
		if match.name != "" {
			overrides[match.name] = directive.expected + match.expected[len(directive.replaces):]
		}
	}
	return overrides
}

func (h Harness) exactFileFindings(ctx context.Context, repo repoWorkspace, head string, requirements []exactFileRequirement, overrides map[string]string) ([]exactFileMismatch, []exactFileRequirement, exactFileReviewScope, error) {
	var findings []exactFileMismatch
	var verified []exactFileRequirement
	var overridden bool
	for _, requirement := range requirements {
		name, expected := requirement.name, requirement.expected
		title := "Restore the exact file content specified in the original task, including its required line ending"
		if override, ok := overrides[name]; ok && override != expected {
			expected = override
			overridden = true
			title = exactFilePolicyFindingTitle
		}
		matches, endingMismatch, err := h.exactFileMatches(ctx, repo, head, name, expected)
		if err != nil {
			return nil, nil, exactFileReviewUnchanged, err
		}
		if matches {
			verified = append(verified, exactFileRequirement{name: name, expected: expected})
		} else {
			findings = append(findings, exactFileMismatch{
				finding:        reviewFinding{Severity: "High", Path: name, Line: 1, Title: title, exactFileDigest: exactFileDigest(expected)},
				expected:       expected,
				endingMismatch: endingMismatch,
			})
		}
	}
	// Older journals may reflect only the first directive or the original
	// bytes. Keep those verdicts out of reconciliation when the check changes.
	scope := exactFileReviewUnchanged
	switch {
	case overridden || (len(requirements) > 1 && len(findings) > 0):
		scope = exactFileReviewExtended
	case len(findings) > 0:
		scope = exactFileReviewMismatch
	}
	if len(verified) > 0 {
		scope |= exactFileReviewVerified
	}
	return findings, verified, scope, nil
}

// Coalesce before redaction, which can render unrelated findings identically.
// Keep the harness finding's digest so the repaired bytes can verify its thread.
func mergeExactFileFindings(patch, targetSubdir string, mismatches []exactFileMismatch, reviewerFindings []reviewFinding) []reviewFinding {
	findings := make([]reviewFinding, 0, len(mismatches)+len(reviewerFindings))
	for _, mismatch := range mismatches {
		findings = append(findings, mismatch.finding)
	}
	type location struct {
		path string
		line int
	}
	candidates := slices.Concat(findings, reviewerFindings)
	for i := range candidates {
		candidates[i].Path = path.Clean(strings.TrimSpace(candidates[i].Path))
	}
	inline, _ := inlineReviewFindings(patch, candidates)
	anchored := make(map[location]bool, len(inline))
	for _, comment := range inline {
		anchored[location{comment.Path, comment.Line}] = true
	}
	severities := []string{"low", "medium", "high", "critical"}
	reviewerKey := func(finding reviewFinding) reviewFinding {
		finding.Severity = ""
		finding.ExactFileContentMismatch = false
		return finding
	}
	reviewerIndexes := make(map[reviewFinding]int)
	// Identical reviewer evidence shares the flag before matching the harness finding.
	for _, finding := range reviewerFindings {
		if finding.ExactFileContentMismatch {
			reviewerIndexes[reviewerKey(finding)] = -1
		}
	}
	for _, finding := range reviewerFindings {
		key := reviewerKey(finding)
		index, tracked := reviewerIndexes[key]
		if tracked && index == -1 {
			finding.ExactFileContentMismatch = true
		}
		name := path.Clean(strings.TrimSpace(finding.Path))
		i := slices.IndexFunc(mismatches, func(mismatch exactFileMismatch) bool {
			return mismatch.finding.Path == name
		})
		if i >= 0 && matchesExactFileFinding(mismatches[i], finding, targetSubdir) {
			// Prefer the harness line when it can be published inline.
			if !anchored[location{name, findings[i].Line}] && anchored[location{name, finding.Line}] {
				findings[i].Line = finding.Line
			}
		} else {
			// Without a confirmed match, only coalesce identical reviewer evidence.
			if tracked && index >= 0 {
				i = index
			} else if tracked || i >= 0 || isExactFileReviewerFinding(finding) {
				reviewerIndexes[key] = len(findings)
				i = -1
			}
		}
		if i < 0 {
			findings = append(findings, finding)
			continue
		}
		rank := slices.Index(severities, strings.ToLower(strings.TrimSpace(finding.Severity)))
		retainedRank := slices.Index(severities, strings.ToLower(strings.TrimSpace(findings[i].Severity)))
		if rank > retainedRank {
			findings[i].Severity = finding.Severity
		}
	}
	return findings
}

func isExactFileByteMismatchTitle(title string) bool {
	title = strings.TrimSuffix(normalizeReviewWhitespace(title), ".")
	return strings.EqualFold(title, exactFilePublicFindingTitle) ||
		strings.EqualFold(title, "The committed contents do not match the required bytes")
}

func isExactFileReviewerFinding(finding reviewFinding) bool {
	title := normalizeReviewWhitespace(finding.Title)
	return finding.ExactFileContentMismatch || isExactFileByteMismatchTitle(title) ||
		exactFileAddEndingTitle.MatchString(title) || exactFileRemoveEndingTitle.MatchString(title)
}

func matchesExactFileFinding(mismatch exactFileMismatch, finding reviewFinding, targetSubdir string) bool {
	if path.Clean(strings.TrimSpace(finding.Path)) != mismatch.finding.Path {
		return false
	}
	if finding.ExactFileContentMismatch {
		return true
	}
	title := strings.TrimSpace(finding.Title)
	normalized := normalizeReviewWhitespace(title)
	if normalized == mismatch.finding.Title || isExactFileByteMismatchTitle(title) {
		return true
	}
	if mismatch.endingMismatch == exactMissingLF && exactFileAddEndingTitle.MatchString(normalized) {
		return true
	}
	if mismatch.endingMismatch == exactCRLFInsteadOfLF && strings.EqualFold(strings.TrimSuffix(normalized, "."), "Use LF instead of CRLF") {
		return true
	}
	// An explicit whole-file directive describes the bytes regardless of its diff anchor.
	if match := exactFileDirective.FindStringIndex(title); match != nil && match[0] == 0 && match[1] == len(strings.TrimSuffix(title, ".")) {
		return slices.ContainsFunc(parseExactFileDirectives(title, ""), func(directive exactFileRequirement) bool {
			return directive.expected == mismatch.expected && (directive.name == mismatch.finding.Path ||
				path.Join(filepath.ToSlash(targetSubdir), directive.name) == mismatch.finding.Path)
		})
	}
	if finding.Line != mismatch.finding.Line {
		return false
	}
	// Match literal directives while preserving whitespace and case in the payload.
	literal := strings.TrimRight(mismatch.expected, "\r\n")
	if match := exactFileReplacementTitle.FindStringSubmatch(title); match != nil {
		return strings.Trim(match[2], "`\"") == literal
	}
	if match := exactFileSetLineTitle.FindStringSubmatch(title); match != nil {
		return match[1]+match[2]+match[3] == literal
	}
	if match := exactFileFirstLineRequirementTitle.FindStringSubmatch(title); match != nil {
		return match[2]+match[3]+match[4] == literal
	}
	if match := exactFileWholeFileRequirementTitle.FindStringSubmatch(title); match != nil {
		// Bare words such as "executable" may describe properties other than content.
		return (match[4] == "" || strings.EqualFold(match[1], "contain")) && match[2]+match[3]+match[4] == literal
	}
	return false
}

func verifiedExactFilePrompt(head string, verified []exactFileRequirement) string {
	if len(verified) == 0 {
		return ""
	}
	var prompt strings.Builder
	fmt.Fprintf(&prompt, "\n\nHarness exact-file verification for commit %s. Committed bytes match the effective requirement, including the line ending, for:\n", head)
	for _, file := range verified {
		fmt.Fprintf(&prompt, "- %q\n", file.name)
	}
	prompt.WriteString("Treat these checks as authoritative, including when the captured review instructions override the original task. Omit findings that dispute these byte checks or request different bytes to satisfy those same requirements. Continue reviewing for unrelated defects, including on these paths.")
	return prompt.String()
}

// Match explicit byte directives from reviewers that omit the structured flag.
// Keep general prose and findings about other properties of the file.
const exactFileTitleEnd = `(?: (?:per|according to|as required by) the original (?:task|prompt))?(?:[.!])?$`

var exactFileReplacementTitle = regexp.MustCompile("(?i)^(?:replace|change) (`[^`]+`|\"[^\"]+\"|[a-z0-9_-]+) (?:with|to) (`[^`]+`|\"[^\"]+\"|[a-z0-9_-]+)" + exactFileTitleEnd)
var exactFileSetLineTitle = regexp.MustCompile("(?i)^(?:set|change) (?:line 1|the first line) to (?:`([^`]*)`|\"([^\"]*)\"|([a-z0-9_-]+))" + exactFileTitleEnd)
var exactFileFirstLineRequirementTitle = regexp.MustCompile("(?i)^(?:line 1|the first line) must (be|remain|contain) (?:the )?(?:`([^`]*)`|\"([^\"]*)\"|([a-z0-9_-]+))(?: marker)?" + exactFileTitleEnd)
var exactFileWholeFileRequirementTitle = regexp.MustCompile("(?i)^the (?:file|content) must (be|remain|contain) (?:the )?(?:`([^`]*)`|\"([^\"]*)\"|([a-z0-9_-]+))(?: marker)?" + exactFileTitleEnd)
var exactFileDeleteTitle = regexp.MustCompile("(?i)^(?:delete|remove) (?:the file )?(`[a-z0-9_./-]+`|[a-z0-9_./-]+?)" + exactFileTitleEnd)
var exactFileRestoreTitle = regexp.MustCompile("(?i)^(?:restore|revert to|the (?:line|file|content|marker) must (?:be|remain|contain)) (?:the )?(`[^`]+`|\"[^\"]+\"|[a-z0-9_-]+)(?: marker)?" + exactFileTitleEnd)
var exactFileAddEndingTitle = regexp.MustCompile(`(?i)^(?:add|missing) (?:the |a )?(?:required )?(?:final |trailing )newline(?: at (?:EOF|the end of the file))?` + exactFileTitleEnd)
var exactFileRemoveEndingTitle = regexp.MustCompile(`(?i)^(?:remove|strip|drop|omit) (?:the |a )?(?:final |trailing )?newline(?: from the file| at (?:EOF|the end of the file))?` + exactFileTitleEnd)

func contradictsVerifiedFile(finding reviewFinding, file exactFileRequirement, taskRequirements []exactFileRequirement) bool {
	if path.Clean(strings.TrimSpace(finding.Path)) != file.name {
		return false
	}
	if finding.ExactFileContentMismatch {
		return true
	}
	for _, requirement := range parseExactFileDirectives(finding.Title, "") {
		if requirement.name == file.name && requirement.expected != file.expected {
			return true
		}
	}
	title := strings.TrimSpace(finding.Title)
	if match := exactFileDeleteTitle.FindStringSubmatch(title); match != nil && path.Clean(strings.Trim(match[1], "`")) == file.name {
		return true
	}
	literal := strings.TrimRight(file.expected, "\r\n")
	if match := exactFileSetLineTitle.FindStringSubmatch(title); match != nil {
		return match[1]+match[2]+match[3] != literal
	}
	if match := exactFileFirstLineRequirementTitle.FindStringSubmatch(title); match != nil {
		target := match[2] + match[3] + match[4]
		if strings.EqualFold(match[1], "contain") {
			return !strings.Contains(literal, target)
		}
		return target != literal
	}
	if match := exactFileWholeFileRequirementTitle.FindStringSubmatch(title); match != nil {
		target := match[2] + match[3] + match[4]
		if strings.EqualFold(match[1], "contain") {
			return !strings.Contains(file.expected, target)
		}
		// Bare words after "be" or "remain" may describe a file property.
		if match[4] == "" {
			return target != literal && target != file.expected
		}
	}
	if finding.Line != 1 {
		return false
	}
	if strings.HasSuffix(file.expected, "\n") && exactFileRemoveEndingTitle.MatchString(title) {
		return true
	}
	if match := exactFileReplacementTitle.FindStringSubmatch(title); match != nil {
		return strings.Trim(match[1], "`\"") == literal && strings.Trim(match[2], "`\"") != literal
	}
	if match := exactFileRestoreTitle.FindStringSubmatch(title); match != nil {
		target := strings.Trim(match[1], "`\"")
		return slices.ContainsFunc(taskRequirements, func(task exactFileRequirement) bool {
			original := strings.TrimRight(task.expected, "\r\n")
			return task.name == file.name && original != literal && strings.EqualFold(target, original)
		})
	}
	return false
}

func filterVerifiedExactFileFindings(outcome reviewOutcome, verified, requirements []exactFileRequirement) (reviewOutcome, int) {
	if outcome.Status != "findings" || outcome.MergeReady {
		return outcome, 0
	}
	count := len(outcome.Findings)
	outcome.Findings = slices.DeleteFunc(outcome.Findings, func(finding reviewFinding) bool {
		return slices.ContainsFunc(verified, func(file exactFileRequirement) bool {
			return contradictsVerifiedFile(finding, file, requirements)
		})
	})
	ignored := count - len(outcome.Findings)
	if ignored > 0 {
		// Free text can repeat a discarded claim.
		outcome.Summary = ""
		outcome.Positives = nil
	}
	return outcome, ignored
}

var commaSeparatedHexBytes = regexp.MustCompile(`(?i)\b0x[0-9a-f]{2}\b(?:[[:space:]]*,[[:space:]]*0x[0-9a-f]{2}\b)+`)
var escapedHexBytes = regexp.MustCompile(`(?i)(?:\\x[0-9a-f]{2})+`)
var encodedEscapePrefix = regexp.MustCompile(`\\(?:[uUx]|[0-3][0-7]{2})`)
var decimalByteList = regexp.MustCompile(
	`\[\]byte\{[[:space:]]*[0-9]+(?:[[:space:]]*,[[:space:]]*[0-9]+)*[[:space:]]*,?[[:space:]]*\}|` +
		`\b[0-9]+(?:[[:space:]]*,[[:space:]]*[0-9]+)+\b|\[[0-9]+(?:[[:space:]]+[0-9]+)*\]`,
)

type exactFileRedactor struct {
	spellings *strings.Replacer
	decimal   map[string]bool
	values    map[string]bool
}

func decodeExactFileEscape(text string) (string, int) {
	if len(text) < 2 {
		return "", 0
	}
	switch text[1] {
	case '/':
		return "/", 2
	case '"', '\\', 'b', 'f', 'n', 'r', 't':
		decoded, _ := strconv.Unquote(`"` + text[:2] + `"`)
		return decoded, 2
	case 'x', '0', '1', '2', '3':
		if value, _, tail, err := strconv.UnquoteChar(text, '"'); err == nil {
			return string([]byte{byte(value)}), len(text) - len(tail)
		}
	case 'U':
		if value, _, tail, err := strconv.UnquoteChar(text, '"'); err == nil {
			return string(value), len(text) - len(tail)
		}
	case 'u':
		if len(text) < 6 {
			return "", 0
		}
		first, err := strconv.ParseUint(text[2:6], 16, 16)
		if err != nil {
			return "", 0
		}
		if !utf16.IsSurrogate(rune(first)) {
			return string(rune(first)), 6
		}
		if len(text) >= 12 && text[6:8] == "\\u" {
			second, err := strconv.ParseUint(text[8:12], 16, 16)
			if err == nil {
				if decoded := utf16.DecodeRune(rune(first), rune(second)); decoded != '\uFFFD' {
					return string(decoded), 12
				}
			}
		}
	}
	return "", 0
}

func (r *exactFileRedactor) redactEncodedEscapes(text string) string {
	hasStringEscapes := encodedEscapePrefix.MatchString(text)
	if !hasStringEscapes && !strings.Contains(text, "%") {
		return text
	}
	// Track the source offset of each decoded byte so matches can be replaced
	// in the original prose without changing unrelated escapes.
	decoded := make([]byte, 0, len(text))
	offsets := make([]int, 0, len(text)+1)
	for i := 0; i < len(text); {
		if hasStringEscapes && text[i] == '\\' {
			if unescaped, n := decodeExactFileEscape(text[i:]); n > 0 {
				for range len(unescaped) {
					offsets = append(offsets, i)
				}
				decoded = append(decoded, unescaped...)
				i += n
				continue
			}
		}
		offsets = append(offsets, i)
		if text[i] == '%' && i+3 <= len(text) {
			if unescaped, err := url.PathUnescape(text[i : i+3]); err == nil {
				decoded = append(decoded, unescaped[0])
				i += 3
				continue
			}
		}
		decoded = append(decoded, text[i])
		i++
	}
	if len(decoded) == len(text) {
		return text
	}
	offsets = append(offsets, len(text))
	ends := make([]int, len(text))
	plain := string(decoded)
	for value := range r.values {
		for next := 0; next < len(plain); {
			match := strings.Index(plain[next:], value)
			if match < 0 {
				break
			}
			start := next + match
			from, to := offsets[start], offsets[start+len(value)]
			if to-from > len(value) {
				ends[from] = max(ends[from], to)
			}
			next = start + 1
		}
	}
	var result strings.Builder
	end := 0
	for i := 0; i < len(text); i++ {
		if i >= end {
			if ends[i] == 0 {
				result.WriteByte(text[i])
			} else {
				result.WriteString("[exact-file value]")
			}
		}
		end = max(end, ends[i])
	}
	return result.String()
}

func (r *exactFileRedactor) Replace(text string) string {
	text = r.redactEncodedEscapes(text)
	text = escapedHexBytes.ReplaceAllStringFunc(text, func(escaped string) string {
		hex := strings.ReplaceAll(strings.ToLower(escaped), `\x`, "")
		if r.spellings.Replace(hex) != hex {
			return "[exact-file value]"
		}
		return escaped
	})
	text = commaSeparatedHexBytes.ReplaceAllStringFunc(text, func(list string) string {
		// Normalize byte lists to the same form as the space-separated hex dump.
		normalized := strings.ToLower(normalizeReviewWhitespace(strings.ReplaceAll(list, ",", " ")))
		if r.spellings.Replace(normalized) != normalized {
			return normalized
		}
		return list
	})
	// Compare full decimal lists so ordinary line numbers remain readable.
	text = decimalByteList.ReplaceAllStringFunc(text, func(list string) string {
		listValues := strings.Trim(strings.TrimPrefix(list, "[]byte"), "[]{}")
		normalized := normalizeReviewWhitespace(strings.ReplaceAll(listValues, ",", " "))
		if r.decimal[normalized] {
			return "[exact-file value]"
		}
		return list
	})
	return r.spellings.Replace(text)
}

func exactFileReviewRedactor(requirements, policy []exactFileRequirement, overrides map[string]string) *exactFileRedactor {
	var spellings []string
	decimal := make(map[string]bool)
	values := make(map[string]bool)
	addByteSpellings := func(value string) {
		prefixedUpper := fmt.Sprintf("%# X", value)
		compactPrefixedUpper := fmt.Sprintf("%#X", value)
		lowerHex, upperHex := fmt.Sprintf("% x", value), fmt.Sprintf("% X", value)
		spellings = append(spellings, lowerHex, upperHex,
			strings.ReplaceAll(lowerHex, " ", ":"), strings.ReplaceAll(upperHex, " ", ":"),
			fmt.Sprintf("%x", value), fmt.Sprintf("%X", value),
			fmt.Sprintf("%# x", value), prefixedUpper, strings.ReplaceAll(prefixedUpper, "0X", "0x"),
			fmt.Sprintf("%#x", value), compactPrefixedUpper, strings.ReplaceAll(compactPrefixedUpper, "0X", "0x"))
		list := fmt.Sprint([]byte(value))
		decimal[list[1:len(list)-1]] = true
		if strings.TrimSpace(value) != "" {
			spellings = append(spellings, url.PathEscape(value), url.QueryEscape(value))
		}
		if value != "" {
			values[value] = true
			for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
				spellings = append(spellings, encoding.EncodeToString([]byte(value)))
			}
		}
	}
	add := func(expected string) {
		literal := strings.TrimSuffix(strings.TrimSuffix(expected, "\n"), "\r")
		quoted := strconv.Quote(expected)
		spellings = append(spellings, quoted)
		addByteSpellings(expected)
		if literal != "" && literal != expected {
			addByteSpellings(literal)
		}
		// Bare whitespace also appears in ordinary review prose.
		if strings.TrimSpace(literal) != "" {
			spellings = append(spellings, strconv.Quote(literal), quoted[1:len(quoted)-1], literal)
		}
	}
	for _, requirement := range requirements {
		add(requirement.expected)
	}
	for _, directive := range policy {
		if !directive.deleted {
			add(directive.expected)
		}
	}
	for _, override := range overrides {
		add(override)
	}
	if len(spellings) == 0 {
		return nil
	}
	// Review formatting can collapse whitespace within a literal or hex dump.
	for _, spelling := range spellings {
		if normalized := normalizeReviewWhitespace(spelling); normalized != "" && normalized != spelling {
			spellings = append(spellings, normalized)
		}
	}
	// Match full byte representations before any shorter literal they contain.
	slices.SortStableFunc(spellings, func(a, b string) int { return len(b) - len(a) })
	var replacements []string
	for _, spelling := range spellings {
		replacements = append(replacements, spelling, "[exact-file value]")
	}
	return &exactFileRedactor{spellings: strings.NewReplacer(replacements...), decimal: decimal, values: values}
}

func redactExactFileReview(outcome reviewOutcome, redact *exactFileRedactor, requirements []exactFileRequirement, overrides map[string]string, verified []exactFileRequirement) reviewOutcome {
	redactText := func(value string) string { return redact.Replace(normalizeReviewWhitespace(value)) }
	outcome.Summary = redactText(outcome.Summary)
	outcome.Positives = slices.Clone(outcome.Positives)
	for i, positive := range outcome.Positives {
		outcome.Positives[i] = redactText(positive)
	}
	outcome.Findings = slices.Clone(outcome.Findings)
	for i := range outcome.Findings {
		finding := &outcome.Findings[i]
		name := path.Clean(strings.TrimSpace(finding.Path))
		_, overridden := overrides[name]
		exactPath := overridden || slices.ContainsFunc(requirements, func(requirement exactFileRequirement) bool {
			return requirement.name == name
		})
		if exactPath && !slices.ContainsFunc(verified, func(file exactFileRequirement) bool { return file.name == name }) {
			// Exact-file finding titles can express bytes in arbitrary formats.
			// The original title stays available to the repair agent.
			finding.Title = exactFilePublicFindingTitle
		} else {
			finding.Title = redactText(finding.Title)
		}
		finding.Severity = redactText(finding.Severity)
		finding.ExactFileContentMismatch = false
		finding.exactFileDigest = ""
	}
	return outcome
}

func (h Harness) exactFileMatches(ctx context.Context, repo repoWorkspace, head, name, expected string) (bool, exactEndingMismatch, error) {
	// Compare Git object IDs so checkout filters and worktree files cannot affect
	// the result. Neither the expected literal nor the blob enters command logs.
	entry, err := h.runCommand(ctx, "review", gitCommand(repo.Dir, "--no-replace-objects", "ls-tree",
		"--full-tree", head, "--", ":(literal)"+name))
	if err != nil {
		return false, exactEndingUnconfirmed, fmt.Errorf("inspect exact file requirement for %q: %w", name, err)
	}
	// Standard ls-tree records use "mode type object\tpath".
	metadata, _, ok := strings.Cut(entry.Stdout, "\t")
	fields := strings.Fields(metadata)
	if !ok || len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
		return false, exactEndingUnconfirmed, nil
	}
	matches, err := h.exactFileBlobMatches(ctx, repo, name, fields[2], expected)
	withoutLF, requiresLF := strings.CutSuffix(expected, "\n")
	if err != nil || matches || !requiresLF {
		return matches, exactEndingUnconfirmed, err
	}
	// Confirm that adding LF alone satisfies the requirement before folding in
	// an unflagged newline finding.
	missingFinalLF, err := h.exactFileBlobMatches(ctx, repo, name, fields[2], withoutLF)
	if err != nil {
		return false, exactEndingUnconfirmed, err
	}
	if missingFinalLF {
		return false, exactMissingLF, nil
	}
	if !strings.HasSuffix(withoutLF, "\r") {
		crlf, err := h.exactFileBlobMatches(ctx, repo, name, fields[2], withoutLF+"\r\n")
		if err != nil {
			return false, exactEndingUnconfirmed, err
		}
		if crlf {
			return false, exactCRLFInsteadOfLF, nil
		}
	}
	return false, exactEndingUnconfirmed, nil
}

func (h Harness) exactFileBlobMatches(ctx context.Context, repo repoWorkspace, name, blob, expected string) (bool, error) {
	cmd := gitCommand(repo.Dir, "hash-object", "--stdin")
	cmd.Stdin = expected
	hash, err := h.runCommand(ctx, "review", cmd)
	if err != nil {
		return false, fmt.Errorf("hash exact file requirement for %q: %w", name, err)
	}
	return blob == strings.TrimSpace(hash.Stdout), nil
}
