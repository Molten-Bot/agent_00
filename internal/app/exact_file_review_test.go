package app

import (
	"maps"
	"slices"
	"testing"
)

func TestParseExactFileDirectivesMarkdown(t *testing.T) {
	t.Parallel()
	prompt := "- Create first.txt containing exactly JSON and LF.\n" +
		"- ````text\nCreate example.txt containing exactly JSON and LF.\n```\n" +
		"Create still-fenced.txt containing exactly JSON and LF.\n  ````\n" +
		"10. ```text\n    Create ordered-example.txt containing exactly JSON and LF.\n    ```\n" +
		"> Example only. Create quoted-example.txt containing exactly JSON and LF.\n" +
		"  - > Example only. Create quoted-list-example.txt containing exactly JSON and LF.\n" +
		"    Create indented-example.txt containing exactly JSON and LF.\n" +
		" \tCreate tabbed-example.txt containing exactly JSON and LF.\n" +
		"  2) Write second.txt with a single line with the literal word `ABC` followed by CRLF.\n" +
		"~~~ text\nCreate unclosed-example.txt containing exactly JSON and LF."
	want := []exactFileRequirement{
		{name: "docs/first.txt", expected: "JSON\n"},
		{name: "docs/second.txt", expected: "ABC\r\n"},
	}
	if got := parseExactFileDirectives(prompt, "docs"); !slices.Equal(got, want) {
		t.Fatalf("requirements = %#v, want %#v", got, want)
	}
}

func TestParseExactFileDirectivesMarkdownLiteralsCommentsAndFinalDeletion(t *testing.T) {
	t.Parallel()
	prompt := "Write quoted.txt with a single line with the literal word `JSON` followed by `LF`.\n" +
		"<!-- Create hidden.txt containing exactly WRONG and LF. -->\n" +
		"Create temporary.txt containing exactly PENDING and LF. Then delete temporary.txt before committing.\n" +
		"Create restored.txt containing exactly OLD and LF. Then delete restored.txt. Write restored.txt with exactly NEW and LF.\n" +
		"<!--\nCreate multiline-hidden.txt containing exactly WRONG and LF.\n-->\n" +
		"Create visible.txt containing exactly RIGHT and LF."
	want := []exactFileRequirement{
		{name: "quoted.txt", expected: "JSON\n"},
		{name: "restored.txt", expected: "NEW\n"},
		{name: "visible.txt", expected: "RIGHT\n"},
	}
	if got := parseExactFileDirectives(prompt, ""); !slices.Equal(got, want) {
		t.Fatalf("requirements = %#v, want %#v", got, want)
	}
}

func TestExactFilePolicyOverridesRelativeRepair(t *testing.T) {
	t.Parallel()
	const repair = "The required repair is to replace PENDING with VERIFIED."
	const scopedRepair = "Flag PENDING on line 1 of work.txt and require VERIFIED."
	const quotedRepair = "The required repair is to replace `PENDING` with `VERIFIED`."
	const explicit = "Write work.txt with exactly DEFAULT and LF."
	const task = "Create work.txt containing exactly PENDING and CRLF."
	for _, tc := range []struct {
		name, task, policy string
		want               map[string]string
	}{
		{"retain task line ending", task, explicit + "\n\n" + repair, map[string]string{"work.txt": "VERIFIED\r\n"}},
		{"backtick quoted repair", task, quotedRepair, map[string]string{"work.txt": "VERIFIED\r\n"}},
		{"later explicit policy takes precedence", task, repair + " " + explicit, map[string]string{"work.txt": "DEFAULT\n"}},
		{"ambiguous literal", task + " Write other.txt with exactly PENDING and LF.", repair, nil},
		{"path identifies the requirement", task + " Write other.txt with exactly PENDING and LF.", scopedRepair, map[string]string{"work.txt": "VERIFIED\r\n"}},
		{"path must match", "Write other.txt with exactly PENDING and LF.", scopedRepair, nil},
		{"scoped repair must match original literal", "Write work.txt with exactly OTHER and LF.", scopedRepair, nil},
		{"different literal", "Write work.txt with exactly pending and LF.", repair, nil},
		{"fenced repair example", task, "~~~text\n" + repair + "\n~~~", nil},
		{"quoted repair example", task, "> Example only. " + repair, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := parseExactFileDirectives(tc.task, "")
			directives := parseExactFileRequirements(tc.policy, "", true)
			if got := exactFilePolicyOverrides(directives, requirements); !maps.Equal(got, tc.want) {
				t.Fatalf("overrides = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMatchesExactFileFindingDirective(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		title, expected string
		matches         bool
	}{
		{"Set line 1 to VERIFIED", "VERIFIED\n", true},
		{"The first line must remain `VERIFIED`.", "VERIFIED\n", true},
		{"The file must contain VERIFIED.", "VERIFIED\n", true},
		{"Write work.txt with exactly VERIFIED and LF.", "VERIFIED\n", true},
		{"Write work.txt with exactly VERIFIED and CRLF.", "VERIFIED\n", false},
		{"Write work.txt with exactly VERIFIED and LF. Remove the executable bit.", "VERIFIED\n", false},
		{"The file must remain executable.", "executable\n", false},
		{"Add the required final newline", "VERIFIED\n", false},
		{"The first line must contain `VER`.", "VERIFIED\n", false},
		{"Set line 1 to verified", "VERIFIED\n", false},
		{"Change line 1 to `two  spaces`", "two  spaces\n", true},
		{"Change line 1 to `two spaces`", "two  spaces\n", false},
	} {
		t.Run(tc.title, func(t *testing.T) {
			mismatch := exactFileMismatch{finding: reviewFinding{Path: "work.txt", Line: 1}, expected: tc.expected}
			finding := reviewFinding{Path: "work.txt", Line: 1, Title: tc.title}
			if got := matchesExactFileFinding(mismatch, finding, ""); got != tc.matches {
				t.Fatalf("matchesExactFileFinding = %t, want %t", got, tc.matches)
			}
		})
	}
}

func TestMatchesExactFileFindingDirectiveInTargetSubdir(t *testing.T) {
	t.Parallel()
	mismatch := exactFileMismatch{
		finding:  reviewFinding{Path: "docs/work.txt", Line: 1},
		expected: "VERIFIED\n",
	}
	for _, tc := range []struct {
		title   string
		matches bool
	}{
		{"Write work.txt with exactly VERIFIED and LF.", true},
		{"Write docs/work.txt with exactly VERIFIED and LF.", true},
		{"Write other/work.txt with exactly VERIFIED and LF.", false},
		{"Write work.txt with exactly VERIFIED and CRLF.", false},
	} {
		t.Run(tc.title, func(t *testing.T) {
			finding := reviewFinding{Path: "docs/work.txt", Line: 1, Title: tc.title}
			if got := matchesExactFileFinding(mismatch, finding, "docs"); got != tc.matches {
				t.Fatalf("matchesExactFileFinding = %t, want %t", got, tc.matches)
			}
		})
	}
}

func TestFilterVerifiedExactFileFindings(t *testing.T) {
	t.Parallel()
	verified := []exactFileRequirement{{name: "docs/work.txt", expected: "VERIFIED\n"}}
	requirements := []exactFileRequirement{{name: "docs/work.txt", expected: "PENDING\n"}}
	for _, tc := range []struct {
		name, path, title string
		line              int
		mismatch, discard bool
	}{
		{"structured mismatch", "./docs/work.txt", "Exact content differs", 1, true, true},
		{"explicit replacement", "docs/work.txt", "Replace `VERIFIED` with `PENDING`", 1, false, true},
		{"restore original", "docs/work.txt", "Restore the pending marker", 1, false, true},
		{"original task attribution", "docs/work.txt", "Line 1 must remain PENDING per the original task.", 1, false, true},
		{"original task content", "docs/work.txt", "Line 1 must contain PENDING per the original task.", 1, false, true},
		{"different first-line literal", "docs/work.txt", "Line 1 must be RELEASED", 1, false, true},
		{"different quoted first-line literal", "docs/work.txt", "The first line must remain `RELEASED`.", 0, false, true},
		{"different case on first line", "docs/work.txt", "Line 1 must be verified.", 1, false, true},
		{"verified content", "docs/work.txt", "The first line must contain VERIFIED.", 1, false, false},
		{"substring of verified content", "docs/work.txt", "The first line must contain `VER`.", 1, false, false},
		{"first-line requirement in another file", "docs/other.txt", "Line 1 must be RELEASED", 1, false, false},
		{"content in generated index", "docs/work.txt", "Line 1 must contain PENDING in the generated index", 1, false, false},
		{"set first line", "docs/work.txt", "Set line 1 to PENDING", 1, false, true},
		{"clear first line", "docs/work.txt", "Set line 1 to \"\".", 1, false, true},
		{"set first line to checked value", "docs/work.txt", "Set the first line to VERIFIED.", 1, false, false},
		{"set first line in another output", "docs/work.txt", "Set line 1 to PENDING in the generated index", 1, false, false},
		{"delete verified file", "docs/work.txt", "Delete `./docs/work.txt`.", 2, false, true},
		{"delete another file", "docs/work.txt", "Delete docs/work.txt.bak.", 1, false, false},
		{"remove from index", "docs/work.txt", "Remove docs/work.txt from the generated index.", 1, false, false},
		{"replacement attributed to original task", "docs/work.txt", "Replace VERIFIED with PENDING per the original task.", 1, false, true},
		{"qualifier about another property", "docs/work.txt", "Line 1 must remain PENDING in the generated index", 1, false, false},
		{"wrong line ending", "docs/work.txt", "Write docs/work.txt with exactly VERIFIED and CRLF.", 1, false, true},
		{"remove trailing newline", "docs/work.txt", "Remove the trailing newline", 1, false, true},
		{"remove final newline", "docs/work.txt", "Strip the final newline per the original task.", 1, false, true},
		{"newline on another path", "docs/other.txt", "Remove the trailing newline", 1, false, false},
		{"newline in another output", "docs/work.txt", "Remove the trailing newline from generated output", 1, false, false},
		{"other file", "docs/other.txt", "Replace VERIFIED with PENDING", 1, true, false},
		{"other property", "docs/work.txt", "Remove the executable bit", 1, false, false},
		{"literal mentioned in unrelated finding", "docs/work.txt", "Exclude VERIFIED from the generated index", 1, false, false},
		{"different line", "docs/work.txt", "Restore PENDING", 2, false, false},
		{"different whole-file literal", "docs/work.txt", "The file must contain RELEASED.", 1, false, true},
		{"different whole-file literal without a line", "docs/work.txt", "The content must contain `RELEASED`.", 0, false, true},
		{"different quoted whole-file value", "docs/work.txt", "The file must remain `RELEASED`.", 1, false, true},
		{"substring of verified file", "docs/work.txt", "The file must contain `VER`.", 1, false, false},
		{"whole-file requirement on another path", "docs/other.txt", "The file must contain RELEASED.", 1, false, false},
		{"file permission requirement", "docs/work.txt", "The file must remain executable.", 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finding := reviewFinding{Path: tc.path, Line: tc.line, Title: tc.title, ExactFileContentMismatch: tc.mismatch}
			outcome := reviewOutcome{Status: "findings", Summary: tc.title, Positives: []string{tc.title}, Findings: []reviewFinding{finding}}
			got, ignored := filterVerifiedExactFileFindings(outcome, verified, requirements)
			if tc.discard {
				if ignored != 1 || len(got.Findings) != 0 || got.Summary != "" || len(got.Positives) != 0 || got.Status != "findings" || got.MergeReady {
					t.Fatalf("contradiction survived filtering or became a clean verdict: %+v, ignored=%d", got, ignored)
				}
			} else if ignored != 0 || !slices.Equal(got.Findings, []reviewFinding{finding}) {
				t.Fatalf("unrelated finding changed: %+v, ignored=%d", got, ignored)
			}
		})
	}
}

func TestRedactPercentEncodedExactFileReview(t *testing.T) {
	t.Parallel()
	verified := []exactFileRequirement{{name: "docs/work.txt", expected: "VERIFIED\n"}}
	redact := exactFileReviewRedactor(verified, nil, nil)
	const finding = "Remove the executable bit from "
	for _, encoded := range []string{"%56%45%52%49%46%49%45%44%0a", "VERIFIED%0A", "%56ERIFIED%0A", "VER%49FIED", "%56ERIFI%45D%0a"} {
		outcome := reviewOutcome{
			Status: "findings", Summary: "Checked " + encoded,
			Findings: []reviewFinding{{Path: "docs/work.txt", Line: 1, Title: finding + encoded}},
		}
		got := redactExactFileReview(outcome, redact, verified, nil, verified)
		if got.Summary != "Checked [exact-file value]" || got.Findings[0].Title != finding+"[exact-file value]" {
			t.Errorf("encoded %q: summary = %q, title = %q", encoded, got.Summary, got.Findings[0].Title)
		}
	}
	if got := redact.Replace(finding + "%56ALUE and %ZZ"); got != finding+"%56ALUE and %ZZ" {
		t.Errorf("unrelated percent escapes changed: %q", got)
	}
}

func TestRedactJSONUnicodeEscapedExactFileReview(t *testing.T) {
	t.Parallel()
	verified := []exactFileRequirement{{name: "docs/work.txt", expected: "VÉ🔒\n"}}
	redact := exactFileReviewRedactor(verified, nil, nil)
	const finding = "Remove the executable bit"
	const unrelated = ` (keep \u005a and \uD800)`
	for _, encoded := range []string{
		`\u0056\u00c9\uD83D\udd12\u000a`,
		`V\u00C9🔒\n`,
		`\u0056É\uD83D\uDD12`,
		`\u0056É\U0001F512\n`,
	} {
		outcome := reviewOutcome{
			Status: "findings", Summary: "Checked " + encoded + unrelated,
			Findings: []reviewFinding{{Path: "docs/work.txt", Line: 1, Title: finding + " (" + encoded + ")"}},
		}
		got := redactExactFileReview(outcome, redact, verified, nil, verified)
		if got.Summary != "Checked [exact-file value]"+unrelated || got.Findings[0].Title != finding+" ([exact-file value])" {
			t.Errorf("encoded %q: summary = %q, title = %q", encoded, got.Summary, got.Findings[0].Title)
		}
	}
}

func TestRedactGoEscapedExactFileReview(t *testing.T) {
	t.Parallel()
	verified := []exactFileRequirement{{name: "docs/work.txt", expected: "VERIFIED\n"}}
	redact := exactFileReviewRedactor(verified, nil, nil)
	const finding = "Remove the executable bit"
	const unrelated = ` (keep \x5a, \132, \400, \xZZ, \U0000005A and \U00110000)`
	for _, encoded := range []string{
		`\x56ERIFIED\n`, `VER\x49FIED`, `\x56ERIFI\x45D\x0a`,
		`\126ERIFIED\n`, `VER\111FIED`, `\126ERIFI\x45D\012`,
		`\U00000056ERIFIED\n`, `VER\U00000049FIED`, `\U00000056ERIFI\x45D\012`,
	} {
		outcome := reviewOutcome{
			Status: "findings", Summary: `Checked "` + encoded + `"` + unrelated,
			Findings: []reviewFinding{{Path: "docs/work.txt", Line: 1, Title: finding + " (`" + encoded + "`)"}},
		}
		got := redactExactFileReview(outcome, redact, verified, nil, verified)
		if got.Summary != `Checked "[exact-file value]"`+unrelated || got.Findings[0].Title != finding+" (`[exact-file value]`)" {
			t.Errorf("encoded %q: summary = %q, title = %q", encoded, got.Summary, got.Findings[0].Title)
		}
	}
	if got := redact.Replace(`Checked "\126ERIFIED\n"`); got != `Checked "[exact-file value]"` {
		t.Errorf("standalone octal escape leaked: %q", got)
	}
}
