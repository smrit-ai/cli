package importer

import (
	"testing"

	"github.com/smrit-ai/cli/internal/plan"
)

func TestTextHashIgnoresFrontmatterAndBlankEnds(t *testing.T) {
	want := textHash([]byte("# A\n\nText."))
	for _, same := range []string{"# A\n\nText.\n\n", "\n# A\n\nText.", "---\ntype: note\n---\n\n# A\n\nText.\n", "---\r\ntype: x\r\n---\r\n# A\n\nText."} {
		if textHash([]byte(same)) != want {
			t.Errorf("%q differs", same)
		}
	}
	for _, other := range []string{"# A\n\nText", "---\n# A\n\nText.", "# A\nText.", "\u00a0# A\n\nText.", "\xef\xbb\xbf# A\n\nText.", "\xef\xbb\xbf---\ntype: x\n---\n# A\n\nText."} {
		if textHash([]byte(other)) == want {
			t.Errorf("%q is the same", other)
		}
	}
}

// A file refused for another reason is not taken for a repeat of a file with
// the same text.
func TestRepeatsNeedsTheRefusalToNameTheFile(t *testing.T) {
	ix := newLinkIndex(prepared{})
	ix.docs = []string{"a.md", "b.md"}
	b := plan.Entry{PlanEntry: plan.PlanEntry{Path: "b.md"}}
	ix.text["a.md"], ix.text["b.md"] = "h", "h"
	if got := ix.repeats(b, "This file has the same text as a.md, which comes first in this import."); got != "a.md" {
		t.Errorf("%q", got)
	}
	if got := ix.repeats(b, "b.md has an invalid type and could not be imported"); got != "" {
		t.Errorf("%q", got)
	}
}

func TestIsStub(t *testing.T) {
	for text, want := range map[string]bool{
		"": true, "# TODO": true, "# A\n\n \t\n## B": true, "#\r\n   ###### C": true,
		"text": false, "# A\n\ntext": false, "#tag": false, "    # code": false, "####### seven": false,
	} {
		if isStub([]byte(text)) != want {
			t.Errorf("%q", text)
		}
	}
}
