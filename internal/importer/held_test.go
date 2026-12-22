package importer

import (
	"testing"

	"github.com/smrit-ai/cli/internal/plan"
)

func TestTextHashIgnoresFrontmatterAndBlankEnds(t *testing.T) {
	want := textHash([]byte("# A\n\nText."))
	for _, same := range []string{"# A\n\nText.\n\n", "\n# A\n\nText.", "---\ntype: note\n---\n\n# A\n\nText.\n", "\xef\xbb\xbf---\r\ntype: x\r\n---\r\n# A\n\nText."} {
		if textHash([]byte(same)) != want {
			t.Errorf("%q differs", same)
		}
	}
	for _, other := range []string{"# A\n\nText", "---\n# A\n\nText.", "# A\nText.", "\u00a0# A\n\nText."} {
		if textHash([]byte(other)) == want {
			t.Errorf("%q is the same", other)
		}
	}
}

// A file refused for another reason is not taken for a copy of a file with
// the same text.
func TestCopyOfNeedsTheRefusalToNameTheFile(t *testing.T) {
	ix := newLinkIndex(prepared{})
	es := []plan.Entry{{PlanEntry: plan.PlanEntry{Path: "a.md"}}, {PlanEntry: plan.PlanEntry{Path: "b.md"}}}
	ix.text["a.md"], ix.text["b.md"] = "h", "h"
	if got := ix.copyOf(es[1], "This file has the same text as a.md, which comes first in this import.", es); got != "a.md" {
		t.Errorf("%q", got)
	}
	if got := ix.copyOf(es[1], "b.md has an invalid type and could not be imported", es); got != "" {
		t.Errorf("%q", got)
	}
}
