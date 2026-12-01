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

func TestExactFilePolicyOverridesRelativeRepair(t *testing.T) {
	t.Parallel()
	const repair = "The required repair is to replace PENDING with VERIFIED."
	const scopedRepair = "Flag PENDING on line 1 of work.txt and require VERIFIED."
	const explicit = "Write work.txt with exactly DEFAULT and LF."
	const task = "Create work.txt containing exactly PENDING and CRLF."
	for _, tc := range []struct {
		name, task, policy string
		want               map[string]string
	}{
		{"retain task line ending", task, explicit + "\n\n" + repair, map[string]string{"work.txt": "VERIFIED\r\n"}},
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
			if got := exactFilePolicyOverrides(tc.policy, "", requirements); !maps.Equal(got, tc.want) {
				t.Fatalf("overrides = %q, want %q", got, tc.want)
			}
		})
	}
}
